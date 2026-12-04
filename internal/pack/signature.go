package pack

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// Catalog signing (docs/catalog-signing.md). The content hash pins a skill's files, but whoever controls the paws
// server or its database could change the files and the hash together. So each catalog skill version also carries
// signatures over a manifest of its files, made outside the server with a key in AWS KMS that only Unbound's signing
// workflow may use. paws checks them with the public keys below before it installs anything.

// signingKeys are the catalog signing public keys this build trusts: PEM SubjectPublicKeyInfo, ECDSA P-256. To rotate,
// add the new key, release, sign the catalog with it, and drop the old key in a later release.
var signingKeys = []string{
	// Unbound's catalog signing key (AWS KMS, alias/paws-catalog-signing) goes here once it exists.
}

// testSigningKeys adds keys to a test build only: base64 DER SubjectPublicKeyInfo, comma-separated, set with
// -ldflags "-X github.com/websentry-ai/paws/internal/pack.testSigningKeys=...". Release builds leave it empty.
var testSigningKeys string

// requireSignatures says whether a catalog skill with no valid signature is refused. It is off while the catalog's
// existing versions get signed: until then paws refuses only a signature by a key it trusts that doesn't check out.
// A later release turns it on. PAWS_REQUIRE_SIGNED_SKILLS=1 turns it on early; nothing turns it off.
var requireSignatures = false

const (
	manifestType    = "paws.skill-version"
	manifestVersion = 1
)

// Signature is one signature of a skill version, as the backend serves it.
type Signature struct {
	KeyID     string `json:"key_id"`
	Manifest  string `json:"manifest"`  // base64 of the exact signed bytes: the version's manifest, JSON
	Signature string `json:"signature"` // base64 of the ASN.1 DER ECDSA signature over sha256(manifest)
}

// SkillSignatures returns a skill version's signatures by content hash; none (and no error) when the backend has
// none. The CLI points it at the paws backend; tests replace it. Nil means no source, which counts as unsigned.
var SkillSignatures func(ctx context.Context, hash string) ([]Signature, error)

// SignatureError is a catalog skill paws refused to install because of its signature.
type SignatureError struct {
	Skill  string
	Reason string
}

func (e *SignatureError) Error() string {
	return fmt.Sprintf("refusing to install %s: %s", e.Skill, e.Reason)
}

type manifest struct {
	V           int            `json:"v"`
	Type        string         `json:"type"`
	Skill       string         `json:"skill"`
	ContentHash string         `json:"content_hash"`
	Files       []manifestFile `json:"files"`
}

type manifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Exec   bool   `json:"exec"`
}

type trustedKey struct {
	id  string
	key *ecdsa.PublicKey
}

// trusted parses the built-in keys. A key that doesn't parse is a broken build, and every check reports it.
func trusted() ([]trustedKey, error) {
	var ders [][]byte
	for _, p := range signingKeys {
		block, _ := pem.Decode([]byte(p))
		if block == nil {
			return nil, fmt.Errorf("a built-in catalog signing key is not PEM")
		}
		ders = append(ders, block.Bytes)
	}
	for _, s := range strings.Split(testSigningKeys, ",") {
		if s = strings.TrimSpace(s); s != "" {
			der, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return nil, fmt.Errorf("a test catalog signing key is not base64: %w", err)
			}
			ders = append(ders, der)
		}
	}
	var keys []trustedKey
	for _, der := range ders {
		k, err := x509.ParsePKIXPublicKey(der)
		pub, ok := k.(*ecdsa.PublicKey)
		if err != nil || !ok || pub.Curve != elliptic.P256() {
			return nil, fmt.Errorf("a built-in catalog signing key is not an ECDSA P-256 public key")
		}
		sum := sha256.Sum256(der)
		keys = append(keys, trustedKey{id: hex.EncodeToString(sum[:])[:16], key: pub})
	}
	return keys, nil
}

func signaturesRequired() bool {
	return requireSignatures || os.Getenv("PAWS_REQUIRE_SIGNED_SKILLS") == "1"
}

// VerifySkill checks the catalog signatures of skill name's files fsys, which hash to hash (the caller checked that).
// A signature by a trusted key must cover exactly these files: their paths, bytes and executable bits, under this
// skill's name. One that doesn't is refused always, and so is a failed signature read once this build trusts a key;
// a skill with no signature by a trusted key is refused only once signatures are required.
func VerifySkill(ctx context.Context, name, hash string, fsys fs.FS) error {
	keys, err := trusted()
	if err != nil {
		return &SignatureError{Skill: name, Reason: err.Error()}
	}
	var sigs []Signature
	if SkillSignatures != nil {
		if sigs, err = SkillSignatures(ctx, hash); err != nil {
			// A backend from before signing answers 404, which the source reports as no signatures. Any other failure
			// could be a server hiding a bad signature, so once this build trusts a key it refuses.
			if signaturesRequired() || len(keys) > 0 {
				return &SignatureError{Skill: name, Reason: "could not read its catalog signature: " + err.Error()}
			}
			sigs = nil
		}
	}
	var known []Signature
	for _, s := range sigs {
		for _, k := range keys {
			if s.KeyID == k.id {
				known = append(known, s)
			}
		}
	}
	if len(known) == 0 {
		if signaturesRequired() {
			return &SignatureError{Skill: name, Reason: "its files are not signed by Unbound's catalog key"}
		}
		return nil
	}
	var reason string
	for _, s := range known {
		if reason = checkSignature(keys, s, name, hash, fsys); reason == "" {
			return nil
		}
	}
	return &SignatureError{Skill: name, Reason: reason}
}

// checkSignature returns why s doesn't vouch for fsys as name's files with this hash, or "" when it does.
func checkSignature(keys []trustedKey, s Signature, name, hash string, fsys fs.FS) string {
	const tampered = "; the files may have been changed on the paws server"
	data, err1 := base64.StdEncoding.DecodeString(s.Manifest)
	sig, err2 := base64.StdEncoding.DecodeString(s.Signature)
	if err1 != nil || err2 != nil {
		return "its catalog signature is not valid base64" + tampered
	}
	sum := sha256.Sum256(data)
	ok := false
	for _, k := range keys {
		if k.id == s.KeyID && ecdsa.VerifyASN1(k.key, sum[:], sig) {
			ok = true
		}
	}
	if !ok {
		return "its catalog signature does not verify" + tampered
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil || m.V != manifestVersion || m.Type != manifestType {
		return "its signed manifest is not a paws skill version manifest"
	}
	if m.Skill != name || m.ContentHash != hash {
		return fmt.Sprintf("its signature is for %s %s, not %s %s"+tampered, m.Skill, m.ContentHash, name, hash)
	}
	if why := sameFiles(m.Files, fsys); why != "" {
		return "its signed manifest doesn't match the files: " + why + tampered
	}
	return ""
}

// sameFiles compares a manifest's file list with fsys's files (the ones HashSkill covers) and their modes.
func sameFiles(want []manifestFile, fsys fs.FS) string {
	got, err := skillFiles(fsys)
	if err != nil {
		return err.Error()
	}
	if len(got) != len(want) {
		return fmt.Sprintf("%d files signed, %d downloaded", len(want), len(got))
	}
	byPath := map[string]manifestFile{}
	for _, f := range want {
		byPath[f.Path] = f
	}
	for _, p := range got {
		f, ok := byPath[p]
		if !ok {
			return fmt.Sprintf("%s is not signed", p)
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err.Error()
		}
		sum := sha256.Sum256(data)
		st, err := fs.Stat(fsys, p)
		if err != nil {
			return err.Error()
		}
		if hex.EncodeToString(sum[:]) != f.SHA256 || int64(len(data)) != f.Size {
			return fmt.Sprintf("%s differs", p)
		}
		if exec := st.Mode().Perm()&0o111 != 0; exec != f.Exec {
			return fmt.Sprintf("%s has another executable bit", p)
		}
	}
	return ""
}
