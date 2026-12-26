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
	// settings; empty lets every signed-in account do so.
	Maintainers []string
}

// IsMaintainer reports whether the account may change releases and their settings.
func (c Config) IsMaintainer(user string) bool {
	return len(c.Maintainers) == 0 || slices.Contains(c.Maintainers, user)
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// storageVariables are every V2_DESKTOP_RELEASE_S3_* variable; setting any of them without the
// endpoint is a partial configuration.
var storageVariables = []string{
	"V2_DESKTOP_RELEASE_S3_ENDPOINT", "V2_DESKTOP_RELEASE_S3_BUCKET", "V2_DESKTOP_RELEASE_S3_ACCESS_KEY",
	"V2_DESKTOP_RELEASE_S3_SECRET_KEY", "V2_DESKTOP_RELEASE_S3_REGION", "V2_DESKTOP_RELEASE_S3_PREFIX",
	"V2_DESKTOP_RELEASE_S3_PATH_STYLE", "V2_DESKTOP_RELEASE_S3_PUBLIC_BASE",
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
	pathStyle := true
	switch getenv("V2_DESKTOP_RELEASE_S3_PATH_STYLE") {
	case "", "true":
	case "false":
		pathStyle = false
	default:
		return Config{}, errors.New("V2_DESKTOP_RELEASE_S3_PATH_STYLE must be true or false")
	}
	prefix := getenv("V2_DESKTOP_RELEASE_S3_PREFIX")
	if prefix == "" {
		prefix = "desktop"
	}
	s := &Storage{
		Endpoint: getenv("V2_DESKTOP_RELEASE_S3_ENDPOINT"), Bucket: getenv("V2_DESKTOP_RELEASE_S3_BUCKET"),
		Region: getenv("V2_DESKTOP_RELEASE_S3_REGION"), Prefix: prefix, PathStyle: pathStyle,
		PublicBase: getenv("V2_DESKTOP_RELEASE_S3_PUBLIC_BASE"),
		AccessKey:  getenv("V2_DESKTOP_RELEASE_S3_ACCESS_KEY"), SecretKey: getenv("V2_DESKTOP_RELEASE_S3_SECRET_KEY"),
	}
	if e := s.Normalize(); e != nil {
		var se *StorageError
		errors.As(e, &se)
		return Config{}, fmt.Errorf("%s is malformed", storageVariable(se.Field))
	}
	c.Storage = s
	return c, nil
}

func storageVariable(field string) string {
	return map[string]string{
		"endpoint": "V2_DESKTOP_RELEASE_S3_ENDPOINT", "bucket": "V2_DESKTOP_RELEASE_S3_BUCKET",
		"region": "V2_DESKTOP_RELEASE_S3_REGION", "prefix": "V2_DESKTOP_RELEASE_S3_PREFIX",
		"publicBase": "V2_DESKTOP_RELEASE_S3_PUBLIC_BASE", "accessKey": "V2_DESKTOP_RELEASE_S3_ACCESS_KEY",
		"secretKey": "V2_DESKTOP_RELEASE_S3_SECRET_KEY",
	}[field]
}

// Registration of storage through the API encrypts the keys with V2_MARKET_CREDENTIAL_KEY, the key
// that already protects marketplace S3 keys, Git credentials and project tokens, so a deployment
// keeps and backs up one key rather than two.

// RegistrationAvailable reports whether storage keys can be encrypted for the database.
func RegistrationAvailable() bool { return pluginmarket.CredentialKeyAvailable() }

// storageBinding ties sealed keys to the endpoint and bucket they were tested against, so keys
// copied next to another endpoint in the database do not open.
func storageBinding(s Storage) string {
	return "desktop-release-storage\x00" + s.Endpoint + "\x00" + s.Bucket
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
