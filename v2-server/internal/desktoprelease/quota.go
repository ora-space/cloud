package desktoprelease

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"
)

// Mode is how the download quota is decided.
type Mode string

const (
	// ModeAuto adjusts the quota from reported download times (additive increase, multiplicative
	// decrease), between MinConcurrent and MaxConcurrent.
	ModeAuto Mode = "auto"
	// ModeFixed keeps the quota at FixedConcurrent.
	ModeFixed Mode = "fixed"
	// ModeOff grants every ticket; tickets then only count downloads.
	ModeOff Mode = "off"
)

// Settings are the quota parameters, shared by every maintainer and changed with a revision.
type Settings struct {
	Mode             Mode    `json:"mode"`
	MinConcurrent    int     `json:"minConcurrent"`
	MaxConcurrent    int     `json:"maxConcurrent"`
	FixedConcurrent  int     `json:"fixedConcurrent"`
	TargetSeconds    int     `json:"targetSeconds"`
	TicketTTLSeconds int     `json:"ticketTtlSeconds"`
	RetryMinSeconds  int     `json:"retryMinSeconds"`
	RetryMaxSeconds  int     `json:"retryMaxSeconds"`
	SampleSize       int     `json:"sampleSize"`
	IncreaseStep     int     `json:"increaseStep"`
	DecreaseFactor   float64 `json:"decreaseFactor"`
}

// DefaultSettings start at ten concurrent downloads and look for the knee from there: a 44 MB
// installer in 20 seconds is about 18 Mbit/s per download.
var DefaultSettings = Settings{
	Mode: ModeAuto, MinConcurrent: 10, MaxConcurrent: 100, FixedConcurrent: 20,
	TargetSeconds: 20, TicketTTLSeconds: 600, RetryMinSeconds: 60, RetryMaxSeconds: 900,
	SampleSize: 5, IncreaseStep: 2, DecreaseFactor: 0.7,
}

// SettingsError names the first parameter that is out of range.
type SettingsError struct {
	Field  string
	Reason string
}

func (e *SettingsError) Error() string { return e.Field + ": " + e.Reason }

// ParseSettings reads a settings object over base: fields it omits keep base's value. It returns
// a *SettingsError for the first field out of range.
func ParseSettings(raw json.RawMessage, base Settings) (Settings, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return Settings{}, &SettingsError{Field: "settings", Reason: "名额参数要是一个对象"}
	}
	s := base
	if v, ok := fields["mode"]; ok {
		var m Mode
		if json.Unmarshal(v, &m) != nil || (m != ModeAuto && m != ModeFixed && m != ModeOff) {
			return Settings{}, &SettingsError{Field: "mode", Reason: "mode 只能是 auto、fixed、off"}
		}
		s.Mode = m
	}
	for _, f := range []struct {
		name     string
		to       *int
		min, max int
	}{
		{"minConcurrent", &s.MinConcurrent, 1, 1000},
		{"maxConcurrent", &s.MaxConcurrent, 1, 1000},
		{"fixedConcurrent", &s.FixedConcurrent, 1, 1000},
		{"targetSeconds", &s.TargetSeconds, 1, 3600},
		{"ticketTtlSeconds", &s.TicketTTLSeconds, 60, 86400},
		{"retryMinSeconds", &s.RetryMinSeconds, 10, 21600},
		{"retryMaxSeconds", &s.RetryMaxSeconds, 10, 21600},
		{"sampleSize", &s.SampleSize, 1, 50},
		{"increaseStep", &s.IncreaseStep, 1, 50},
	} {
		v, ok := fields[f.name]
		if !ok {
			continue
		}
		n, good := number(v)
		if !good || n != math.Trunc(n) || n < float64(f.min) || n > float64(f.max) {
			return Settings{}, &SettingsError{Field: f.name, Reason: fmt.Sprintf("%s 要是 %d 到 %d 之间的整数", f.name, f.min, f.max)}
		}
		*f.to = int(n)
	}
	if v, ok := fields["decreaseFactor"]; ok {
		n, good := number(v)
		if !good || n < 0.1 || n > 0.95 {
			return Settings{}, &SettingsError{Field: "decreaseFactor", Reason: "decreaseFactor 要在 0.1 到 0.95 之间"}
		}
		s.DecreaseFactor = n
	}
	switch {
	case s.MaxConcurrent < s.MinConcurrent:
		return Settings{}, &SettingsError{Field: "maxConcurrent", Reason: "上限不能小于下限"}
	case s.RetryMaxSeconds < s.RetryMinSeconds:
		return Settings{}, &SettingsError{Field: "retryMaxSeconds", Reason: "再来间隔的上界不能小于下界"}
	case s.TicketTTLSeconds < 2*s.TargetSeconds:
		return Settings{}, &SettingsError{Field: "ticketTtlSeconds", Reason: "凭证有效期至少是目标时长的 2 倍"}
	}
	return s, nil
}

func number(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == '"' {
		return 0, false
	}
	var n float64
	if json.Unmarshal(raw, &n) != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

// Limit is the number of tickets that may be live at once; ok is false when the mode sets no limit.
func (s Settings) Limit(quota float64) (limit int, ok bool) {
	switch s.Mode {
	case ModeOff:
		return 0, false
	case ModeFixed:
		return s.FixedConcurrent, true
	}
	return int(math.Floor(quota)), true
}

// Sample is one finished download of the current round: whether it succeeded and how long it took.
// An expired ticket is a failed sample.
type Sample struct {
	OK       bool
	Duration time.Duration
}

// Evaluate decides the next quota after a full round of samples. It shrinks the quota when the
// median download (failures count as infinitely slow) is over 1.5 times the target or at least half
// the samples failed, grows it by the step when the median met the target and someone had to wait
// or the quota was used up this round, and otherwise keeps it; the gap between the two lines keeps
// the quota from oscillating. reason is empty when the quota does not change.
func (s Settings) Evaluate(quota float64, samples []Sample, pressured bool) (next float64, reason string) {
	if len(samples) == 0 {
		return quota, ""
	}
	target := time.Duration(s.TargetSeconds) * time.Second
	failed := 0
	durations := make([]float64, len(samples))
	for i, x := range samples {
		if x.OK {
			durations[i] = float64(x.Duration)
		} else {
			failed++
			durations[i] = math.Inf(1)
		}
	}
	middle := median(durations)
	seconds := func(d float64) string {
		if math.IsInf(d, 1) {
			return "超时"
		}
		return fmt.Sprintf("%.1f 秒", time.Duration(d).Seconds())
	}
	switch {
	case 2*failed >= len(samples):
		next = math.Max(float64(s.MinConcurrent), math.Floor(quota*s.DecreaseFactor))
		reason = fmt.Sprintf("%d 次里 %d 次失败或超时", len(samples), failed)
	case middle > 1.5*float64(target):
		next = math.Max(float64(s.MinConcurrent), math.Floor(quota*s.DecreaseFactor))
		reason = fmt.Sprintf("耗时中位数 %s，超过目标的 1.5 倍", seconds(middle))
	case middle <= float64(target) && pressured:
		next = math.Min(float64(s.MaxConcurrent), quota+float64(s.IncreaseStep))
		reason = fmt.Sprintf("耗时中位数 %s，达标且有人排队", seconds(middle))
	default:
		return quota, ""
	}
	if next == quota {
		return quota, ""
	}
	return next, reason
}

// Clamp keeps quota within the current bounds.
func (s Settings) Clamp(quota float64) float64 {
	return math.Min(float64(s.MaxConcurrent), math.Max(float64(s.MinConcurrent), quota))
}

// RetryAfter is how long a refused desktop should wait before asking again: the typical download
// time times the waiting desktops divided by the quota, kept within the retry range, then scaled by
// a random 0.5–1.5 so refused desktops come back spread out. random returns a value in [0, 1).
func (s Settings) RetryAfter(typical time.Duration, waiting, limit int, random float64) int {
	if typical <= 0 {
		typical = time.Duration(s.TargetSeconds) * time.Second
	}
	clamp := func(v float64) float64 {
		return math.Min(float64(s.RetryMaxSeconds), math.Max(float64(s.RetryMinSeconds), v))
	}
	estimate := clamp(typical.Seconds() * float64(max(1, waiting)) / float64(max(1, limit)))
	return int(math.Round(clamp(estimate * (0.5 + random))))
}

// Median returns the median of values, or false when there are none.
func Median(values []time.Duration) (time.Duration, bool) {
	if len(values) == 0 {
		return 0, false
	}
	f := make([]float64, len(values))
	for i, v := range values {
		f[i] = float64(v)
	}
	return time.Duration(median(f)), true
}

func median(values []float64) float64 {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	if math.IsInf(sorted[mid], 1) {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2
}

// Reasons recorded with quota changes the server makes outside a round's evaluation.
const (
	ReasonActivated       = "切换了生效版本，名额回到下限重新调"
	ReasonSettingsChanged = "名额参数改了，落进新的上下限"
)
