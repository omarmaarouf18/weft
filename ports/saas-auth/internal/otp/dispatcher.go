// Package otp defines the OTPDispatcher interface and mock implementations
// for local testing without external SMTP or Meta Graph API calls.
package otp

// OTPDispatcher is the interface for sending OTP codes to users.
// Production implementations would dispatch via SMTP (email) or
// Meta Graph API (WhatsApp/SMS). Mocks disable all network calls.
type OTPDispatcher interface {
	// Dispatch sends the OTP code to the given destination (email/phone).
	// Returns an error if the dispatch fails.
	Dispatch(destination, code string) error

	// Name returns a human-readable label for logging (e.g., "MockSMS").
	Name() string
}

// EmailChangeStage is the point an e-mail change has reached.
type EmailChangeStage int

const (
	// EmailChangeRequested: a code went to the new address; nothing changed yet.
	EmailChangeRequested EmailChangeStage = iota
	// EmailChangeDone: the account now uses the new address.
	EmailChangeDone
)

// EmailChangeNotifier is implemented by a dispatcher that can warn the previous
// address of an account about an e-mail change. It is separate from
// OTPDispatcher because the message carries no code.
type EmailChangeNotifier interface {
	NotifyEmailChange(oldEmail, newEmail string, stage EmailChangeStage) error
}
