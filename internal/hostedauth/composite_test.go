package hostedauth

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// compositeExample is the ML-DSA-65-ES384 example of
// draft-ietf-jose-pq-composite-sigs-07, Appendix A.1 (Figure 4).
type compositeExample struct {
	Pub                      string `json:"pub"`
	Priv                     string `json:"priv"`
	JWS                      string `json:"jws"`
	RawToBeSigned            string `json:"raw_to_be_signed"`
	RawMessageRepresentative string `json:"raw_message_representative"`
}

func loadCompositeExample(t *testing.T) compositeExample {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "ml-dsa-65-es384.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ex compositeExample
	if err := json.Unmarshal(data, &ex); err != nil {
		t.Fatal(err)
	}
	return ex
}

func b64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCompositeDraftExample(t *testing.T) {
	ex := loadCompositeExample(t)

	priv, err := parseCompositePrivateKey(b64(t, ex.Priv))
	if err != nil {
		t.Fatalf("parse priv: %v", err)
	}
	pub, err := parseCompositePublicKey(b64(t, ex.Pub))
	if err != nil {
		t.Fatalf("parse pub: %v", err)
	}
	if !priv.public().equal(pub) {
		t.Fatal("priv does not derive pub")
	}
	if raw, _ := priv.bytes(); !bytes.Equal(raw, b64(t, ex.Priv)) {
		t.Error("priv does not re-serialize to itself")
	}
	if raw, _ := pub.bytes(); !bytes.Equal(raw, b64(t, ex.Pub)) {
		t.Error("pub does not re-serialize to itself")
	}

	if got := messageRepresentative(unhex(t, ex.RawToBeSigned)); !bytes.Equal(got, unhex(t, ex.RawMessageRepresentative)) {
		t.Errorf("M' = %x, want %s", got, ex.RawMessageRepresentative)
	}

	parts := strings.Split(ex.JWS, ".")
	if len(parts) != 3 {
		t.Fatalf("example JWS has %d parts", len(parts))
	}
	header, payload, sig := parts[0], parts[1], parts[2]
	if !strings.Contains(string(b64(t, header)), `"alg":"`+compositeAlg+`"`) {
		t.Fatalf("example header %s is not %s", b64(t, header), compositeAlg)
	}
	if err := signingMethod.Verify(header+"."+payload, b64(t, sig), pub); err != nil {
		t.Fatalf("example JWS rejected: %v", err)
	}
}

func TestCompositeSignatureNeedsBothHalves(t *testing.T) {
	key, err := generateCompositeKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := key.public()
	msg := []byte("header.payload")
	sig, err := key.sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.verify(msg, sig); err != nil {
		t.Fatalf("own signature rejected: %v", err)
	}
	flip := func(i int) []byte {
		s := slices.Clone(sig)
		s[i] ^= 1
		return s
	}
	other, _ := generateCompositeKey()
	otherSig, _ := other.sign(msg)

	cases := map[string][]byte{
		"ML-DSA half only":               sig[:mldsaSignatureSize],
		"ECDSA half only":                sig[mldsaSignatureSize:],
		"ML-DSA bit flipped":             flip(10),
		"ECDSA bit flipped":              flip(len(sig) - 1),
		"trailing byte":                  slices.Concat(sig, []byte{0}),
		"ECDSA half from another key":    slices.Concat(sig[:mldsaSignatureSize], otherSig[mldsaSignatureSize:]),
		"ML-DSA half from another key":   slices.Concat(otherSig[:mldsaSignatureSize], sig[mldsaSignatureSize:]),
		"empty":                          nil,
		"signature over another message": otherMessageSig(t, key),
	}
	for name, s := range cases {
		t.Run(name, func(t *testing.T) {
			if err := pub.verify(msg, s); err == nil {
				t.Fatal("verified, want error")
			}
		})
	}
}

func otherMessageSig(t *testing.T, key *compositePrivateKey) []byte {
	t.Helper()
	sig, err := key.sign([]byte("header.other"))
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func TestCompositePrivateKeyRejectsOtherECPrivateKeyForms(t *testing.T) {
	ex := loadCompositeExample(t)
	raw := b64(t, ex.Priv)
	seed, ec := raw[:mldsaSeedSize], raw[mldsaSeedSize:]
	key, err := parseCompositePrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The same key with the optional publicKey field, valid per RFC 5915 but
	// not per RFC 10073.
	withPubEC, err := x509.MarshalECPrivateKey(key.ecdsa)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x509.ParseECPrivateKey(withPubEC); err != nil {
		t.Fatalf("RFC 5915 fixture is not valid ASN.1: %v", err)
	}
	withPub := slices.Concat(seed, withPubEC)
	cases := map[string][]byte{
		"short":          raw[:len(raw)-1],
		"with publicKey": withPub,
		"bad version":    slices.Concat(seed, ec[:4], []byte{0x02}, ec[5:]),
		"other curve":    slices.Concat(seed, ec[:len(ec)-1], []byte{0x23}),
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseCompositePrivateKey(b); err == nil {
				t.Fatal("parsed, want error")
			}
		})
	}
}
