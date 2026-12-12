package cas

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// Digest is a fixed-size 32-byte BLAKE3 digest used as a zero-allocation map key
// and manifest entry digest (converted to hex only at CLI/JSON boundaries).
type Digest [32]byte

var ZeroDigest Digest

func (d Digest) IsZero() bool {
	return d == ZeroDigest
}

func (d Digest) Hex() string {
	if d.IsZero() {
		return ""
	}
	return hex.EncodeToString(d[:])
}

func ParseDigest(s string) (Digest, error) {
	if s == "" {
		return ZeroDigest, nil
	}
	var d Digest
	if len(s) != 64 {
		return ZeroDigest, fmt.Errorf("invalid digest length %d", len(s))
	}
	if _, err := hex.Decode(d[:], []byte(s)); err != nil {
		return ZeroDigest, err
	}
	return d, nil
}

func (d Digest) MarshalJSON() ([]byte, error) {
	if d.IsZero() {
		return []byte(`""`), nil
	}
	var buf [66]byte
	buf[0] = '"'
	hex.Encode(buf[1:65], d[:])
	buf[65] = '"'
	return buf[:], nil
}

func (d *Digest) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	parsed, err := ParseDigest(s)
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}

func (d Digest) MarshalText() ([]byte, error) {
	if d.IsZero() {
		return nil, nil
	}
	out := make([]byte, 64)
	hex.Encode(out, d[:])
	return out, nil
}

func (d *Digest) UnmarshalText(text []byte) error {
	parsed, err := ParseDigest(string(text))
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}
