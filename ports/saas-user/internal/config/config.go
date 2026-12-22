// Package config holds the settings of user-service. The environment is read
// by the service's setup (main.go) through the kit's config reader; this
// package only carries the values and validates the document key.
package config

import (
	"encoding/hex"
	"errors"
	"fmt"
)

// Config is the configuration of the handlers.
type Config struct {
	AppEnv                 string
	AllowTestPaymentBypass bool
	// DigitalPaymentsEnabled turns on non-COD payment methods (wallet
	// bookings, payouts). Default false: production is cash-on-delivery only.
	DigitalPaymentsEnabled bool

	// Peers. Each is the base URL of the service.
	AuthServiceURL         string
	ChatServiceURL         string
	NotificationServiceURL string

	// Service photos: where the encrypted files live, the prefix of their
	// links, the AES-256 key (hex) and the secret that signs the links.
	StorageBaseDir        string
	StorageBaseURL        string
	DocumentEncryptionKey string
	PhotoSigningSecret    string

	// GoogleMapsServerKey authenticates user-service calls to Google Maps
	// Platform (Places API New, Geocoding API, and future Routes API). Optional:
	// when empty, geo endpoints answer 503 geo_unavailable and nothing else changes.
	GoogleMapsServerKey string
}

// DevDocumentEncryptionKey is the DOCUMENT_ENCRYPTION_KEY published in
// saas-core's infrastructure/.env.example. It is a syntactically valid
// AES-256 key, so a deployment that copies the example file passes every
// other check, but everything encrypted with it is readable by anyone who
// reads the repository. Outside dev the service refuses to start with it.
// The value is never written to a log or to an error message.
const DevDocumentEncryptionKey = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

// ValidateDocumentEncryptionKey checks that hexKey is a usable AES-256 key:
// exactly 64 hex characters (32 bytes). The error never contains the key.
func ValidateDocumentEncryptionKey(hexKey string) error {
	if hexKey == "" {
		return errors.New("DOCUMENT_ENCRYPTION_KEY is empty")
	}
	keyBytes, err := hex.DecodeString(hexKey)
	if err != nil {
		return errors.New("DOCUMENT_ENCRYPTION_KEY is not a valid hex string")
	}
	if len(keyBytes) != 32 {
		return fmt.Errorf("DOCUMENT_ENCRYPTION_KEY must be 32 bytes (64 hex characters), got %d bytes", len(keyBytes))
	}
	return nil
}
