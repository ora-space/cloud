package desktoprelease

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/wanglongan587/cloud/v2-server/internal/pluginmarket"
)

// Config is the deployment's desktop release configuration, from V2_DESKTOP_RELEASE_*.
type Config struct {
	// Storage is the bucket the deployment configured; nil lets a maintainer register one through
	// the API instead (when V2_MARKET_CREDENTIAL_KEY is set).
	Storage *Storage
	// Maintainers are the account ids allowed to change releases, quota, storage and team
	// settings. Empty denies every change: release management is then read-only, so a deployment
	// that forgot the list does not let every signed-in account publish desktop updates.
	Maintainers []string
}

// IsMaintainer reports whether the account may change releases and their settings.
func (c Config) IsMaintainer(user string) bool { return slices.Contains(c.Maintainers, user) }

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// storageVariables are every V2_DESKTOP_RELEASE_S3_* variable; setting any of them without the
// endpoint is a partial configuration.
var storageVariables = []string{
	"V2_DESKTOP_RELEASE_S3_ENDPOINT", "V2_DESKTOP_RELEASE_S3_BUCKET", "V2_DESKTOP_RELEASE_S3_ACCESS_KEY",
	"V2_DESKTOP_RELEASE_S3_SECRET_KEY", "V2_DESKTOP_RELEASE_S3_PREFIX",
}

// ConfigFromEnv reads and validates the configuration. A storage configuration missing a required
// variable, or any storage variable set without V2_DESKTOP_RELEASE_S3_ENDPOINT, is refused so the
// server never starts half configured. Errors name variables, never their values.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	var c Config
	for _, raw := range strings.Split(getenv("V2_DESKTOP_RELEASE_MAINTAINERS"), ",") {
		id := strings.ToLower(strings.TrimSpace(raw))
		if id == "" {
			continue
		}
		if !uuidPattern.MatchString(id) {
			return Config{}, errors.New("V2_DESKTOP_RELEASE_MAINTAINERS must list account ids (UUIDs) separated by commas")
		}
		if !slices.Contains(c.Maintainers, id) {
			c.Maintainers = append(c.Maintainers, id)
		}
	}
	if getenv("V2_DESKTOP_RELEASE_S3_ENDPOINT") == "" {
		for _, name := range storageVariables {
			if getenv(name) != "" {
				return Config{}, fmt.Errorf("%s is set but V2_DESKTOP_RELEASE_S3_ENDPOINT is not; set the whole storage configuration or none of it", name)
			}
		}
		return c, nil
	}
	for _, name := range []string{"V2_DESKTOP_RELEASE_S3_BUCKET", "V2_DESKTOP_RELEASE_S3_ACCESS_KEY", "V2_DESKTOP_RELEASE_S3_SECRET_KEY"} {
		if getenv(name) == "" {
			return Config{}, fmt.Errorf("%s is required when V2_DESKTOP_RELEASE_S3_ENDPOINT is set", name)
		}
	}
	prefix := getenv("V2_DESKTOP_RELEASE_S3_PREFIX")
	s := &Storage{
		Endpoint: getenv("V2_DESKTOP_RELEASE_S3_ENDPOINT"), Bucket: getenv("V2_DESKTOP_RELEASE_S3_BUCKET"),
		Prefix:    prefix, // Normalize defaults it
		AccessKey: getenv("V2_DESKTOP_RELEASE_S3_ACCESS_KEY"), SecretKey: getenv("V2_DESKTOP_RELEASE_S3_SECRET_KEY"),
	}
	if e := s.Normalize(); e != nil {
		var se *StorageError
		errors.As(e, &se)
		if se.Field == "endpoint" {
			return Config{}, errors.New("V2_DESKTOP_RELEASE_S3_ENDPOINT must be an https origin such as https://s3.example.com (http only for a loopback host)")
		}
		return Config{}, fmt.Errorf("%s is malformed", storageVariable(se.Field))
	}
	c.Storage = s
	return c, nil
}

func storageVariable(field string) string {
	return map[string]string{
		"endpoint": "V2_DESKTOP_RELEASE_S3_ENDPOINT", "bucket": "V2_DESKTOP_RELEASE_S3_BUCKET",
		"prefix": "V2_DESKTOP_RELEASE_S3_PREFIX", "accessKey": "V2_DESKTOP_RELEASE_S3_ACCESS_KEY",
		"secretKey": "V2_DESKTOP_RELEASE_S3_SECRET_KEY",
	}[field]
}

// Registration of storage through the API encrypts the keys with V2_MARKET_CREDENTIAL_KEY, the key
// that already protects marketplace S3 keys, Git credentials and project tokens, so a deployment
// keeps and backs up one key rather than two.

// RegistrationAvailable reports whether storage keys can be encrypted for the database.
func RegistrationAvailable() bool { return pluginmarket.CredentialKeyAvailable() }

// storageBinding is the AES-GCM associated data of sealed storage keys: a purpose and format
// version, so ciphertext sealed for another use of V2_MARKET_CREDENTIAL_KEY never opens here, and
// the endpoint and bucket the keys were tested against, so keys copied next to another endpoint in
// the database do not open either.
func storageBinding(s Storage) string {
	return "desktop-release-storage/v1/" + s.Endpoint + "/" + s.Bucket
}

// SealKeys encrypts s's access and secret key for storage at rest.
func SealKeys(s Storage) ([]byte, error) {
	return pluginmarket.SealCredentials(pluginmarket.Credentials{AccessKey: s.AccessKey, SecretKey: s.SecretKey}, storageBinding(s))
}

// OpenKeys decrypts the keys SealKeys sealed for s's endpoint and bucket into s.
func OpenKeys(s *Storage, sealed []byte) error {
	c, e := pluginmarket.OpenCredentials(sealed, storageBinding(*s))
	if e != nil {
		return e
	}
	s.AccessKey, s.SecretKey = c.AccessKey, c.SecretKey
	return nil
}
