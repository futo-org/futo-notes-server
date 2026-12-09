package hostedauth

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"slices"

	"github.com/golang-jwt/jwt/v5"
)

// The composite ML-DSA-65 + ECDSA P-384 signature of RFC 10073
// (id-MLDSA65-ECDSA-P384-SHA512), under the JOSE name draft-ietf-jose-pq-
// composite-sigs gives it. A token verifies only if both component signatures
// do, so it stays sound while either ML-DSA or P-384 holds.
const (
	compositeAlg    = "ML-DSA-65-ES384"
	compositePrefix = "CompositeAlgorithmSignatures2025"
	compositeLabel  = "COMPSIG-MLDSA65-ECDSA-P384-SHA512"
)

// compositeOID is id-MLDSA65-ECDSA-P384-SHA512, the algorithm of the PKCS#8
// and SPKI encodings. RFC 10073 requires its parameters to be absent.
var compositeOID = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 6, 46}

// The one ECPrivateKey (RFC 5915) encoding RFC 10073 allows for a P-384 key:
// version 1, the 48-byte scalar, the curve OID, and no public key.
var (
	ecPrivateKeyPrefix = []byte{0x30, 0x3e, 0x02, 0x01, 0x01, 0x04, 0x30}
	ecPrivateKeySuffix = []byte{0xa0, 0x07, 0x06, 0x05, 0x2b, 0x81, 0x04, 0x00, 0x22}
)

const (
	mldsaSeedSize    = mldsa.PrivateKeySize
	p384ScalarSize   = 48
	p384PointSize    = 1 + 2*p384ScalarSize
	ecPrivateKeySize = 64
)

var (
	mldsaPublicKeySize = mldsa.MLDSA65().PublicKeySize()
	mldsaSignatureSize = mldsa.MLDSA65().SignatureSize()
)

type compositePrivateKey struct {
	mldsa *mldsa.PrivateKey
	ecdsa *ecdsa.PrivateKey
}

type compositePublicKey struct {
	mldsa *mldsa.PublicKey
	ecdsa *ecdsa.PublicKey
}

func generateCompositeKey() (*compositePrivateKey, error) {
	ml, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return nil, fmt.Errorf("generate ML-DSA-65 key: %w", err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate P-384 key: %w", err)
	}
	return &compositePrivateKey{mldsa: ml, ecdsa: ec}, nil
}

// bytes is SerializePrivateKey: the ML-DSA seed, then the ECPrivateKey.
func (k *compositePrivateKey) bytes() ([]byte, error) {
	d, err := k.ecdsa.Bytes()
	if err != nil {
		return nil, err
	}
	return slices.Concat(k.mldsa.Bytes(), ecPrivateKeyPrefix, d, ecPrivateKeySuffix), nil
}

func (k *compositePrivateKey) public() *compositePublicKey {
	return &compositePublicKey{mldsa: k.mldsa.PublicKey(), ecdsa: &k.ecdsa.PublicKey}
}

func (k *compositePrivateKey) equal(o *compositePrivateKey) bool {
	return k.mldsa.Equal(o.mldsa) && k.ecdsa.Equal(o.ecdsa)
}

// parseCompositePrivateKey is DeserializePrivateKey. Any ECPrivateKey other
// than the one fixed encoding is rejected, as RFC 10073 requires.
func parseCompositePrivateKey(b []byte) (*compositePrivateKey, error) {
	if len(b) != mldsaSeedSize+ecPrivateKeySize {
		return nil, fmt.Errorf("composite private key is %d bytes, want %d", len(b), mldsaSeedSize+ecPrivateKeySize)
	}
	seed, ec := b[:mldsaSeedSize], b[mldsaSeedSize:]
	d, ok := bytes.CutPrefix(ec, ecPrivateKeyPrefix)
	if ok {
		d, ok = bytes.CutSuffix(d, ecPrivateKeySuffix)
	}
	if !ok {
		return nil, errors.New("composite private key: malformed P-384 ECPrivateKey")
	}
	ml, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		return nil, fmt.Errorf("composite private key: %w", err)
	}
	ecKey, err := ecdsa.ParseRawPrivateKey(elliptic.P384(), d)
	if err != nil {
		return nil, fmt.Errorf("composite private key: %w", err)
	}
	return &compositePrivateKey{mldsa: ml, ecdsa: ecKey}, nil
}

// bytes is SerializePublicKey: the ML-DSA public key, then the uncompressed
// P-384 point.
func (k *compositePublicKey) bytes() ([]byte, error) {
	point, err := k.ecdsa.Bytes()
	if err != nil {
		return nil, err
	}
	return slices.Concat(k.mldsa.Bytes(), point), nil
}

func (k *compositePublicKey) equal(o *compositePublicKey) bool {
	return k.mldsa.Equal(o.mldsa) && k.ecdsa.Equal(o.ecdsa)
}

// parseCompositePublicKey is DeserializePublicKey.
func parseCompositePublicKey(b []byte) (*compositePublicKey, error) {
	if len(b) != mldsaPublicKeySize+p384PointSize {
		return nil, fmt.Errorf("composite public key is %d bytes, want %d", len(b), mldsaPublicKeySize+p384PointSize)
	}
	ml, err := mldsa.NewPublicKey(mldsa.MLDSA65(), b[:mldsaPublicKeySize])
	if err != nil {
		return nil, fmt.Errorf("composite public key: %w", err)
	}
	ec, err := ecdsa.ParseUncompressedPublicKey(elliptic.P384(), b[mldsaPublicKeySize:])
	if err != nil {
		return nil, fmt.Errorf("composite public key: %w", err)
	}
	return &compositePublicKey{mldsa: ml, ecdsa: ec}, nil
}

// messageRepresentative is RFC 10073's M' with the empty application context
// that JOSE mandates: Prefix || Label || 0x00 || SHA-512(M).
func messageRepresentative(message []byte) []byte {
	ph := sha512.Sum512(message)
	return slices.Concat([]byte(compositePrefix), []byte(compositeLabel), []byte{0}, ph[:])
}

// sign returns the ML-DSA signature over M' (with the Label as its context)
// followed by the DER ECDSA-with-SHA-384 signature over M'.
func (k *compositePrivateKey) sign(message []byte) ([]byte, error) {
	m := messageRepresentative(message)
	mlSig, err := k.mldsa.Sign(rand.Reader, m, &mldsa.Options{Context: compositeLabel})
	if err != nil {
		return nil, fmt.Errorf("ML-DSA sign: %w", err)
	}
	digest := sha512.Sum384(m)
	ecSig, err := ecdsa.SignASN1(rand.Reader, k.ecdsa, digest[:])
	if err != nil {
		return nil, fmt.Errorf("ECDSA sign: %w", err)
	}
	return slices.Concat(mlSig, ecSig), nil
}

func (k *compositePublicKey) verify(message, sig []byte) error {
	if len(sig) <= mldsaSignatureSize {
		return errors.New("composite signature too short")
	}
	m := messageRepresentative(message)
	if err := mldsa.Verify(k.mldsa, m, sig[:mldsaSignatureSize], &mldsa.Options{Context: compositeLabel}); err != nil {
		return fmt.Errorf("ML-DSA component: %w", err)
	}
	digest := sha512.Sum384(m)
	if !ecdsa.VerifyASN1(k.ecdsa, digest[:], sig[mldsaSignatureSize:]) {
		return errors.New("ECDSA component: verification failed")
	}
	return nil
}

// pkcs8 and spki are the PKCS#8 and SubjectPublicKeyInfo envelopes. The key
// field holds SerializePrivateKey or SerializePublicKey output as-is.
type pkcs8 struct {
	Version    int
	Algorithm  pkix.AlgorithmIdentifier
	PrivateKey []byte
}

type spki struct {
	Algorithm pkix.AlgorithmIdentifier
	PublicKey asn1.BitString
}

func marshalCompositePKCS8(k *compositePrivateKey) ([]byte, error) {
	raw, err := k.bytes()
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(pkcs8{Algorithm: pkix.AlgorithmIdentifier{Algorithm: compositeOID}, PrivateKey: raw})
}

func marshalCompositeSPKI(k *compositePublicKey) ([]byte, error) {
	raw, err := k.bytes()
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(spki{
		Algorithm: pkix.AlgorithmIdentifier{Algorithm: compositeOID},
		PublicKey: asn1.BitString{Bytes: raw, BitLength: 8 * len(raw)},
	})
}

// parseCompositePKCS8 accepts only the exact DER marshalCompositePKCS8
// writes: version 0, the composite OID without parameters, no attributes.
func parseCompositePKCS8(der []byte) (*compositePrivateKey, error) {
	var p pkcs8
	if _, err := asn1.Unmarshal(der, &p); err != nil {
		return nil, fmt.Errorf("parse PKCS#8: %w", err)
	}
	if !p.Algorithm.Algorithm.Equal(compositeOID) {
		return nil, fmt.Errorf("want an %s key (OID %s), got OID %s", compositeAlg, compositeOID, p.Algorithm.Algorithm)
	}
	key, err := parseCompositePrivateKey(p.PrivateKey)
	if err != nil {
		return nil, err
	}
	if canonical, err := marshalCompositePKCS8(key); err != nil || !bytes.Equal(canonical, der) {
		return nil, errors.New("non-canonical PKCS#8 encoding")
	}
	return key, nil
}

// parseCompositeSPKI accepts only the exact DER marshalCompositeSPKI writes.
func parseCompositeSPKI(der []byte) (*compositePublicKey, error) {
	var p spki
	if _, err := asn1.Unmarshal(der, &p); err != nil {
		return nil, fmt.Errorf("parse public key: %w", err)
	}
	if !p.Algorithm.Algorithm.Equal(compositeOID) {
		return nil, fmt.Errorf("want an %s key (OID %s), got OID %s", compositeAlg, compositeOID, p.Algorithm.Algorithm)
	}
	key, err := parseCompositePublicKey(p.PublicKey.Bytes)
	if err != nil {
		return nil, err
	}
	if canonical, err := marshalCompositeSPKI(key); err != nil || !bytes.Equal(canonical, der) {
		return nil, errors.New("non-canonical public key encoding")
	}
	return key, nil
}

// signingMethod is the JWS algorithm every hosted token uses.
var signingMethod jwt.SigningMethod = compositeMethod{}

func init() {
	jwt.RegisterSigningMethod(compositeAlg, func() jwt.SigningMethod { return signingMethod })
}

type compositeMethod struct{}

func (compositeMethod) Alg() string { return compositeAlg }

func (compositeMethod) Sign(signingString string, key any) ([]byte, error) {
	k, ok := key.(*compositePrivateKey)
	if !ok {
		return nil, jwt.ErrInvalidKeyType
	}
	return k.sign([]byte(signingString))
}

func (compositeMethod) Verify(signingString string, sig []byte, key any) error {
	k, ok := key.(*compositePublicKey)
	if !ok {
		return jwt.ErrInvalidKeyType
	}
	if err := k.verify([]byte(signingString), sig); err != nil {
		return fmt.Errorf("%w: %w", jwt.ErrSignatureInvalid, err)
	}
	return nil
}
