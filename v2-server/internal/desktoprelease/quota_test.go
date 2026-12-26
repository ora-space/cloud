package desktoprelease

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestParseSettingsRanges(t *testing.T) {
	got, e := ParseSettings(json.RawMessage(`{"mode":"fixed","fixedConcurrent":30}`), DefaultSettings)
	if e != nil || got.Mode != ModeFixed || got.FixedConcurrent != 30 || got.MinConcurrent != 10 {
		t.Fatalf("partial settings = %+v %v", got, e)
	}
	for body, field := range map[string]string{
		`{"mode":"fast"}`:                               "mode",
		`{"minConcurrent":0}`:                           "minConcurrent",
		`{"minConcurrent":2.5}`:                         "minConcurrent",
		`{"minConcurrent":"10"}`:                        "minConcurrent",
		`{"maxConcurrent":1001}`:                        "maxConcurrent",
		`{"minConcurrent":50,"maxConcurrent":40}`:       "maxConcurrent",
		`{"ticketTtlSeconds":59}`:                       "ticketTtlSeconds",
		`{"targetSeconds":400,"ticketTtlSeconds":600}`:  "ticketTtlSeconds",
		`{"retryMinSeconds":9}`:                         "retryMinSeconds",
		`{"retryMaxSeconds":21601}`:                     "retryMaxSeconds",
		`{"retryMinSeconds":600,"retryMaxSeconds":300}`: "retryMaxSeconds",
		`{"sampleSize":51}`:                             "sampleSize",
		`{"increaseStep":0}`:                            "increaseStep",
		`{"decreaseFactor":0.96}`:                       "decreaseFactor",
		`{"decreaseFactor":0.05}`:                       "decreaseFactor",
		`[]`:                                            "settings",
	} {
		_, e := ParseSettings(json.RawMessage(body), DefaultSettings)
		var se *SettingsError
		if !errors.As(e, &se) || se.Field != field {
			t.Errorf("%s = %v, want field %s", body, e, field)
		}
	}
	if _, e := ParseSettings(json.RawMessage(`{"targetSeconds":300,"ticketTtlSeconds":600,"decreaseFactor":0.95}`), DefaultSettings); e != nil {
		t.Errorf("boundary values refused: %v", e)
	}
}

func samples(ok bool, seconds ...int) []Sample {
	out := make([]Sample, len(seconds))
	for i, s := range seconds {
		out[i] = Sample{OK: ok, Duration: time.Duration(s) * time.Second}
	}
	return out
}

func TestEvaluateIsAdditiveIncreaseMultiplicativeDecrease(t *testing.T) {
	s := DefaultSettings
	// Fast and someone waited: grow by the step.
	if next, reason := s.Evaluate(20, samples(true, 8, 9, 10, 12, 30), true); next != 22 || reason == "" {
		t.Errorf("fast with pressure = %v %q", next, reason)
	}
	// Fast but nobody waited: nothing to learn.
	if next, reason := s.Evaluate(20, samples(true, 8, 9, 10, 12, 30), false); next != 20 || reason != "" {
		t.Errorf("fast without pressure = %v %q", next, reason)
	}
	// Median over 1.5 × target: shrink by the factor.
	if next, _ := s.Evaluate(20, samples(true, 31, 32, 40, 50, 60), true); next != 14 {
		t.Errorf("slow = %v, want 14", next)
	}
	// Between target and 1.5 × target: keep.
	if next, reason := s.Evaluate(20, samples(true, 25, 25, 25, 25, 25), true); next != 20 || reason != "" {
		t.Errorf("buffer zone = %v %q", next, reason)
	}
	// Half or more failed (expired tickets count as failures): shrink, never below the minimum.
	mixed := append(samples(true, 5, 5), samples(false, 600, 600, 600)...)
	if next, reason := s.Evaluate(12, mixed, true); next != 10 || reason != "5 次里 3 次失败或超时" {
		t.Errorf("failures = %v %q", next, reason)
	}
	// Already at the maximum: no change recorded.
	if next, reason := s.Evaluate(100, samples(true, 1, 1, 1, 1, 1), true); next != 100 || reason != "" {
		t.Errorf("at max = %v %q", next, reason)
	}
}

func TestRetryAfterStaysInRange(t *testing.T) {
	s := DefaultSettings
	for _, r := range []float64{0, 0.25, 0.5, 0.999} {
		got := s.RetryAfter(20*time.Second, 300, 10, r)
		if got < s.RetryMinSeconds || got > s.RetryMaxSeconds {
			t.Errorf("retry %d out of range", got)
		}
	}
	// 20 s × 30 waiting ÷ 10 = 60 s estimate; random 0.5 gives exactly the estimate.
	if got := s.RetryAfter(20*time.Second, 30, 10, 0.5); got != 60 {
		t.Errorf("retry = %d, want 60", got)
	}
	if got := s.RetryAfter(0, 0, 0, 0); got != s.RetryMinSeconds {
		t.Errorf("retry without data = %d", got)
	}
}

func TestLimitFollowsMode(t *testing.T) {
	s := DefaultSettings
	if n, ok := s.Limit(13.9); !ok || n != 13 {
		t.Errorf("auto = %d %v", n, ok)
	}
	s.Mode = ModeFixed
	if n, ok := s.Limit(13.9); !ok || n != 20 {
		t.Errorf("fixed = %d %v", n, ok)
	}
	s.Mode = ModeOff
	if _, ok := s.Limit(13.9); ok {
		t.Error("off has a limit")
	}
}
