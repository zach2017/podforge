package signer

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// PublicKey is a validated OpenSSH public key.
type PublicKey struct {
	Type        string // for example ssh-ed25519
	Blob        []byte // SSH wire encoding
	Bits        int    // RSA modulus size; 0 for other key types
	Fingerprint string // SHA256:... as printed by ssh-keygen -l
}

// AuthorizedKey renders the key as "type base64" without a comment.
func (k PublicKey) AuthorizedKey() string {
	return k.Type + " " + base64.StdEncoding.EncodeToString(k.Blob)
}

// allowedKeyTypes are the subject key types the CA is willing to certify.
// DSA is obsolete and certificates are never accepted as subject keys.
var allowedKeyTypes = map[string]bool{
	"ssh-ed25519":                        true,
	"ecdsa-sha2-nistp256":                true,
	"ecdsa-sha2-nistp384":                true,
	"ecdsa-sha2-nistp521":                true,
	"ssh-rsa":                            true,
	"sk-ssh-ed25519@openssh.com":         true,
	"sk-ecdsa-sha2-nistp256@openssh.com": true,
}

// MinRSABits is the smallest RSA modulus the CA certifies.
const MinRSABits = 3072

const maxPublicKeyLine = 8 << 10

var base64Re = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)

func readString(b []byte) (s, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(n) > uint64(len(b)-4) {
		return nil, nil, false
	}
	return b[4 : 4+n], b[4+n:], true
}

// ParsePublicKey validates one line in authorized_keys format
// ("type base64 [comment]") and rejects anything the CA should not sign.
func ParsePublicKey(line string) (PublicKey, error) {
	var k PublicKey
	line = strings.TrimSpace(line)
	if line == "" {
		return k, errors.New("public key is empty")
	}
	if len(line) > maxPublicKeyLine {
		return k, errors.New("public key is too long")
	}
	if strings.ContainsAny(line, "\r\n\x00") {
		return k, errors.New("public key must be a single line")
	}
	if strings.Contains(line, "PRIVATE KEY") {
		return k, errors.New("this looks like a private key; paste the .pub file instead")
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return k, errors.New(`public key must look like "ssh-ed25519 AAAA... comment"`)
	}
	typ, b64 := fields[0], fields[1]
	if strings.Contains(typ, "-cert-") {
		return k, errors.New("this is a certificate, not a public key")
	}
	if !allowedKeyTypes[typ] {
		return k, fmt.Errorf("unsupported key type %q (use ssh-ed25519, ecdsa or rsa >= %d bits)", typ, MinRSABits)
	}
	if !base64Re.MatchString(b64) {
		return k, errors.New("public key data is not valid base64")
	}
	blob, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return k, errors.New("public key data is not valid base64")
	}
	inner, rest, ok := readString(blob)
	if !ok || string(inner) != typ {
		return k, errors.New("public key data does not match its declared type")
	}
	if typ == "ssh-rsa" {
		_, rest, ok = readString(rest) // public exponent
		if !ok {
			return k, errors.New("malformed RSA public key")
		}
		n, _, ok := readString(rest)
		if !ok {
			return k, errors.New("malformed RSA public key")
		}
		for len(n) > 0 && n[0] == 0 {
			n = n[1:]
		}
		k.Bits = len(n) * 8
		if k.Bits < MinRSABits {
			return k, fmt.Errorf("RSA key has %d bits; at least %d are required (ed25519 is recommended)", k.Bits, MinRSABits)
		}
	}
	sum := sha256.Sum256(blob)
	k.Type, k.Blob = typ, blob
	k.Fingerprint = "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
	return k, nil
}

var (
	keyIDRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/+=-]{0,127}$`)
	principalRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,127}$`)
)

// ValidateKeyID checks the identity string embedded in (and logged with) a
// certificate. The character set is restricted because the value is passed to
// ssh-keygen as an argument and ends up in sshd's auth log.
func ValidateKeyID(id string) error {
	if !keyIDRe.MatchString(id) {
		return errors.New("key id must be 1-128 characters of A-Z a-z 0-9 . _ : @ / + = -")
	}
	return nil
}

// ValidatePrincipals checks a certificate's principal list. Commas would
// split the ssh-keygen -n argument, so they are not allowed.
func ValidatePrincipals(ps []string) error {
	if len(ps) == 0 {
		return errors.New("at least one principal is required (a certificate without principals is valid for every account)")
	}
	if len(ps) > 64 {
		return errors.New("too many principals (max 64)")
	}
	seen := map[string]bool{}
	for _, p := range ps {
		if !principalRe.MatchString(p) {
			return fmt.Errorf("invalid principal %q", p)
		}
		if seen[p] {
			return fmt.Errorf("duplicate principal %q", p)
		}
		seen[p] = true
	}
	return nil
}
