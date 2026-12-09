package hostedauth

import (
	"bytes"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
)

const (
	pemPrivateType = "PRIVATE KEY"
	pemPublicType  = "PUBLIC KEY"
	pemKidHeader   = "kid"
)

var kidPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// SigningKey is an ML-DSA-65 + P-384 composite private key and the kid stamped
// into the header of every token it signs.
type SigningKey struct {
	kid string
	key *compositePrivateKey
}

// KeySet holds the composite public keys a verifier accepts, by kid. Listing
// an old and a new kid side by side is how keys rotate without downtime.
type KeySet struct {
	keys map[string]*compositePublicKey
}

// GenerateSigningKey returns a fresh composite signing key with the given kid.
func GenerateSigningKey(kid string) (SigningKey, error) {
	if !kidPattern.MatchString(kid) {
		return SigningKey{}, fmt.Errorf("invalid kid %q: want 1-64 of [A-Za-z0-9._-]", kid)
	}
	key, err := generateCompositeKey()
	if err != nil {
		return SigningKey{}, err
	}
	return SigningKey{kid: kid, key: key}, nil
}

// ParseSigningKey parses exactly one PKCS#8 "PRIVATE KEY" PEM block holding a
// composite key and a "kid" PEM header. Text outside the block is ignored.
func ParseSigningKey(data []byte) (SigningKey, error) {
	blocks, err := decodePEM(data)
	if err != nil {
		return SigningKey{}, err
	}
	if len(blocks) != 1 {
		return SigningKey{}, fmt.Errorf("want exactly one PEM block, got %d", len(blocks))
	}
	block := blocks[0]
	if block.Type != pemPrivateType {
		return SigningKey{}, fmt.Errorf("want a %q PEM block, got %q", pemPrivateType, block.Type)
	}
	kid, err := blockKid(block)
	if err != nil {
		return SigningKey{}, err
	}
	key, err := parseCompositePKCS8(block.Bytes)
	if err != nil {
		return SigningKey{}, fmt.Errorf("kid %q: %w", kid, err)
	}
	return SigningKey{kid: kid, key: key}, nil
}

// ParseKeySet parses one or more PKIX "PUBLIC KEY" PEM blocks, each holding a
// composite key and a unique "kid" PEM header. Text between blocks is ignored.
func ParseKeySet(data []byte) (KeySet, error) {
	blocks, err := decodePEM(data)
	if err != nil {
		return KeySet{}, err
	}
	if len(blocks) == 0 {
		return KeySet{}, errors.New("no PEM blocks found")
	}
	keys := make(map[string]*compositePublicKey, len(blocks))
	for _, block := range blocks {
		if block.Type != pemPublicType {
			return KeySet{}, fmt.Errorf("want %q PEM blocks, got %q", pemPublicType, block.Type)
		}
		kid, err := blockKid(block)
		if err != nil {
			return KeySet{}, err
		}
		if _, dup := keys[kid]; dup {
			return KeySet{}, fmt.Errorf("duplicate kid %q", kid)
		}
		key, err := parseCompositeSPKI(block.Bytes)
		if err != nil {
			return KeySet{}, fmt.Errorf("kid %q: %w", kid, err)
		}
		keys[kid] = key
	}
	return KeySet{keys: keys}, nil
}

// KeyID returns the kid this key signs with.
func (k SigningKey) KeyID() string { return k.kid }

// MarshalPEM encodes the key in the format ParseSigningKey reads.
func (k SigningKey) MarshalPEM() ([]byte, error) {
	der, err := marshalCompositePKCS8(k.key)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemPrivateType, Headers: map[string]string{pemKidHeader: k.kid}, Bytes: der}), nil
}

// MarshalPublicPEM encodes the public half in the format ParseKeySet reads.
func (k SigningKey) MarshalPublicPEM() ([]byte, error) {
	der, err := marshalCompositeSPKI(k.key.public())
	if err != nil {
		return nil, fmt.Errorf("marshal public key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemPublicType, Headers: map[string]string{pemKidHeader: k.kid}, Bytes: der}), nil
}

// KeyIDs returns the kids in the set, in no particular order.
func (s KeySet) KeyIDs() []string {
	kids := make([]string, 0, len(s.keys))
	for kid := range s.keys {
		kids = append(kids, kid)
	}
	return kids
}

func decodePEM(data []byte) ([]*pem.Block, error) {
	var blocks []*pem.Block
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		blocks = append(blocks, block)
	}
	// pem.Decode silently stops at a malformed block, which would drop every
	// key after it from a rotation set.
	if bytes.Contains(rest, []byte("-----BEGIN")) {
		return nil, errors.New("malformed PEM block")
	}
	return blocks, nil
}

func blockKid(block *pem.Block) (string, error) {
	kid, ok := block.Headers[pemKidHeader]
	if !ok {
		return "", fmt.Errorf("%s block has no %q PEM header", block.Type, pemKidHeader)
	}
	if !kidPattern.MatchString(kid) {
		return "", fmt.Errorf("invalid kid %q: want 1-64 of [A-Za-z0-9._-]", kid)
	}
	if len(block.Headers) != 1 {
		return "", fmt.Errorf("kid %q: unexpected PEM headers besides %q", kid, pemKidHeader)
	}
	return kid, nil
}
