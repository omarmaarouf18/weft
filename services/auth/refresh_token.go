package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"time"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
)

// A refresh token is
//
//	<64 hex digits> "." base64url(<session>) "." base64url(<tag>)
//
// The digits are 32 random bytes, the secret. <session> is the issue time and
// the expiry (unix milliseconds, 8 bytes each, big endian) and then the
// session id. <tag> is HMAC-SHA256 of everything before the second dot.
//
// Only the record stored under the token's hash makes a token work. The
// session part is for the time after that record is gone: a token that this
// service issued, that has not expired and has no record was used before, and
// the token itself names the session to revoke. Without it the store would have
// to remember every used token for REFRESH_TTL.

// tokenSession is what a refresh token says about itself.
type tokenSession struct {
	SID               string
	IssuedAt, Expires time.Time
}

const tokenTimes = 16 // bytes before the session id

// newRefreshToken issues a token for the session.
func (a *Auth) newRefreshToken(s tokenSession) (string, error) {
	random, err := jwt.NewSecureToken()
	if err != nil {
		return "", err
	}
	return a.signRefreshToken(random, s), nil
}

func (a *Auth) signRefreshToken(random string, s tokenSession) string {
	b := make([]byte, 0, tokenTimes+len(s.SID))
	b = binary.BigEndian.AppendUint64(b, uint64(s.IssuedAt.UnixMilli())) // #nosec G115 -- after 1970
	b = binary.BigEndian.AppendUint64(b, uint64(s.Expires.UnixMilli()))  // #nosec G115 -- after 1970
	b = append(b, s.SID...)
	signed := random + "." + base64.RawURLEncoding.EncodeToString(b)
	return signed + "." + base64.RawURLEncoding.EncodeToString(a.tokenTag(signed))
}

// readRefreshToken returns what token says about itself, or false when this
// service did not sign it: it is made up, it was issued under another OTP_KEY,
// or it is from before refresh tokens were signed.
func (a *Auth) readRefreshToken(token string) (tokenSession, bool) {
	i := strings.LastIndexByte(token, '.')
	if i < 0 {
		return tokenSession{}, false
	}
	signed := token[:i]
	tag, err := base64.RawURLEncoding.DecodeString(token[i+1:])
	if err != nil || !hmac.Equal(tag, a.tokenTag(signed)) {
		return tokenSession{}, false
	}
	_, body, _ := strings.Cut(signed, ".")
	b, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(b) <= tokenTimes {
		return tokenSession{}, false
	}
	return tokenSession{
		SID:      string(b[tokenTimes:]),
		IssuedAt: time.UnixMilli(int64(binary.BigEndian.Uint64(b))),     // #nosec G115 -- signed above
		Expires:  time.UnixMilli(int64(binary.BigEndian.Uint64(b[8:]))), // #nosec G115 -- signed above
	}, true
}

func (a *Auth) tokenTag(signed string) []byte {
	m := hmac.New(sha256.New, a.tokenMAC)
	m.Write([]byte(signed))
	return m.Sum(nil)
}
