package restorekey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/binary"
	"errors"
)

// The two CBOR values a creation message holds are small maps, so this reads
// just the CBOR (RFC 8949) that WebAuthn allows there: definite lengths, no
// tags, no floats.

const maxCBORDepth = 4

var errCBOR = errors.New("invalid CBOR")

type cborReader struct{ b []byte }

// head reads the major type and the argument of the next item.
func (r *cborReader) head() (major byte, arg uint64, err error) {
	if len(r.b) == 0 {
		return 0, 0, errCBOR
	}
	major, info := r.b[0]>>5, r.b[0]&0x1f
	r.b = r.b[1:]
	if info < 24 {
		return major, uint64(info), nil
	}
	if info > 27 {
		return 0, 0, errCBOR // reserved or indefinite length
	}
	n := 1 << (info - 24)
	if len(r.b) < n {
		return 0, 0, errCBOR
	}
	var buf [8]byte
	copy(buf[8-n:], r.b[:n])
	r.b = r.b[n:]
	return major, binary.BigEndian.Uint64(buf[:]), nil
}

// value reads the next item: int64, []byte, string, or nil for the kinds
// nobody here needs.
func (r *cborReader) value(depth int) (any, error) {
	if depth > maxCBORDepth {
		return nil, errCBOR
	}
	major, arg, err := r.head()
	if err != nil {
		return nil, err
	}
	switch major {
	case 0, 1:
		if arg > 1<<62 {
			return nil, errCBOR
		}
		n := int64(arg)
		if major == 1 {
			n = -1 - n
		}
		return n, nil
	case 2, 3:
		if arg > uint64(len(r.b)) {
			return nil, errCBOR
		}
		s := r.b[:arg]
		r.b = r.b[arg:]
		if major == 3 {
			return string(s), nil
		}
		return s, nil
	case 4, 5:
		// Every item takes at least one byte, which bounds the loop.
		if arg > uint64(len(r.b)) {
			return nil, errCBOR
		}
		if major == 5 {
			arg *= 2
		}
		for range arg {
			if _, err := r.value(depth + 1); err != nil {
				return nil, err
			}
		}
		return nil, nil
	case 7:
		if arg < 20 || arg > 22 { // false, true, null
			return nil, errCBOR
		}
		return nil, nil
	default:
		return nil, errCBOR
	}
}

// fields reads a map whose keys are integers or strings.
func (r *cborReader) fields() (map[any]any, error) {
	major, n, err := r.head()
	if err != nil {
		return nil, err
	}
	if major != 5 || n > uint64(len(r.b)) {
		return nil, errCBOR
	}
	m := make(map[any]any)
	for range n {
		k, err := r.value(1)
		if err != nil {
			return nil, err
		}
		switch k.(type) {
		case int64, string:
		default:
			return nil, errCBOR
		}
		if _, dup := m[k]; dup {
			return nil, errCBOR
		}
		if m[k], err = r.value(1); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// authDataFromAttestation returns the authenticator data of an attestation
// object. We ask for no attestation, so the statement itself is not used.
func authDataFromAttestation(b []byte) ([]byte, error) {
	r := cborReader{b}
	m, err := r.fields()
	if err != nil {
		return nil, err
	}
	if len(r.b) != 0 {
		return nil, errCBOR
	}
	authData, ok := m["authData"].([]byte)
	if !ok {
		return nil, errors.New("no authData")
	}
	return authData, nil
}

// parseCOSEKey reads an ES256 key on P-256 (RFC 9053) and returns its
// uncompressed point. Extension data may follow the key.
func parseCOSEKey(b []byte) ([]byte, error) {
	r := cborReader{b}
	m, err := r.fields()
	if err != nil {
		return nil, err
	}
	// 1: key type 2 (EC2), 3: algorithm -7 (ES256), -1: curve 1 (P-256).
	if m[int64(1)] != any(int64(2)) || m[int64(3)] != any(int64(-7)) || m[int64(-1)] != any(int64(1)) {
		return nil, errors.New("not an ES256 key")
	}
	x, okX := m[int64(-2)].([]byte)
	y, okY := m[int64(-3)].([]byte)
	if !okX || !okY || len(x) != 32 || len(y) != 32 {
		return nil, errors.New("invalid coordinates")
	}
	point := append(append([]byte{4}, x...), y...)
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point); err != nil {
		return nil, err
	}
	return point, nil
}
