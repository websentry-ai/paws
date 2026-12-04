package pack

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"sync"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// Catalog signing (docs/catalog-signing.md). The content hash pins a skill's files, but whoever controls the paws
// server or its database could change the files and the hash together. So each catalog skill version also carries a
// Sigstore bundle over a manifest of its files, made outside the server by paws-backend's signing workflow: Fulcio
// certifies the workflow's GitHub Actions identity, and Rekor logs the signature. paws checks the bundle offline,
// against the Sigstore trusted root built into the binary, before it installs anything.

// The one identity whose signatures paws accepts: paws-backend's signing workflow, run from main.
const (
	signerIssuer   = "https://token.actions.githubusercontent.com"
	signerIdentity = "https://github.com/websentry-ai/paws-backend/.github/workflows/sign-catalog.yml@refs/heads/main"
)

// embeddedTrustedRoot is Sigstore's public-good trusted root (Fulcio, Rekor and timestamp authority keys). Each release
// refreshes it (docs/releases.md).
//
//go:embed sigstore_trusted_root.json
var embeddedTrustedRoot []byte

// TrustedRootOverride is a file that replaces the embedded trusted root when it exists: for an emergency, when
// Sigstore rotates a key before a paws release carries it. The CLI points it at $PAWS_HOME/sigstore-trusted-root.json.
var TrustedRootOverride string

// testSigningIdentity adds a signing identity to a test build only (a workflow run on another branch), set with
// -ldflags "-X github.com/websentry-ai/paws/internal/pack.testSigningIdentity=...". Release builds leave it empty.
var testSigningIdentity string

// requireSignatures says whether a catalog skill with no valid signature is refused. It is off while the catalog's
// existing versions get signed: until then paws refuses a signature that verifies but doesn't vouch for these files,
// and unsigned files in place of a copy that was signed (installSkill). A later release turns it on.
// PAWS_REQUIRE_SIGNED_SKILLS=1 turns it on early; nothing turns it off.
var requireSignatures = false

const (
	manifestType    = "paws.skill-version"
	manifestVersion = 1
)

// Signature is one signature of a skill version, as the backend serves it with the version's files.
type Signature struct {
	Manifest string          `json:"manifest"` // base64 of the exact signed bytes: the version's manifest, JSON
	Bundle   json.RawMessage `json:"bundle"`   // the Sigstore bundle over those bytes
}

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

// vouched holds what a signature vouched for in this run: a skill's name, its files' content hash and which of them
// are executable (the hash covers neither), so an install of exactly those files as that skill marks its copy signed
// (installSkill).
var vouched sync.Map

// vouchKey is name's files fsys, which hash to hash, as vouched keys them.
func vouchKey(name, hash string, fsys fs.FS) string {
	key := name + "\x00" + hash
	files, _ := skillFiles(fsys)
	for _, p := range files {
		if st, err := fs.Stat(fsys, p); err == nil && st.Mode().Perm()&0o111 != 0 {
			key += "\x00" + p
		}
	}
	return key
}

func vouchedFor(name string, fsys fs.FS) bool {
	hash, err := HashSkill(fsys)
	if err != nil {
		return false
	}
	_, ok := vouched.Load(vouchKey(name, hash, fsys))
	return ok
}

// SignaturesRequired says whether a catalog skill with no valid signature is refused.
func SignaturesRequired() bool {
	return requireSignatures || os.Getenv("PAWS_REQUIRE_SIGNED_SKILLS") == "1"
}

// trustedRoot is the override file when there is one, else the embedded root.
func trustedRoot() (*root.TrustedRoot, error) {
	data, source := embeddedTrustedRoot, "the built-in Sigstore trusted root"
	if TrustedRootOverride != "" {
		if b, err := os.ReadFile(TrustedRootOverride); err == nil {
			data, source = b, TrustedRootOverride
		}
	}
	tr, err := root.NewTrustedRootFromJSON(data)
	if err != nil {
		return nil, fmt.Errorf("%s doesn't load: %v", source, err)
	}
	return tr, nil
}

const tampered = "; the files may have been changed on the paws server"

// VerifySkill checks the catalog's signatures sigs of skill name's files fsys, which hash to hash (the caller checked
// that). A signature that verifies against the Sigstore trusted root must come from paws-backend's signing workflow
// on main and cover exactly these files (paths, bytes and executable bits) under this skill's name; one that doesn't
// is always refused. A skill with no signature that verifies is refused only once signatures are required.
func VerifySkill(name, hash string, fsys fs.FS, sigs []Signature) error {
	tr, err := trustedRoot()
	if err != nil {
		return &SignatureError{Skill: name, Reason: err.Error()}
	}
	unverified, refused := "", ""
	for _, s := range sigs {
		data, why, verified := checkBundle(tr, s)
		switch {
		case !verified:
			unverified = why
		case why != "":
			refused = why
		default:
			if why = checkManifest(data, name, hash, fsys); why == "" {
				vouched.Store(vouchKey(name, hash, fsys), true)
				return nil
			}
			refused = why
		}
	}
	switch {
	case refused != "":
		return &SignatureError{Skill: name, Reason: refused}
	case !SignaturesRequired():
		return nil
	case unverified != "":
		return &SignatureError{Skill: name, Reason: "its catalog signature doesn't verify: " + unverified}
	}
	return &SignatureError{Skill: name, Reason: "its files are not signed by Unbound's catalog signing workflow"}
}

// checkBundle verifies s's bundle over its manifest against tr: (the manifest bytes, why it doesn't vouch for them, true)
// once the signature verifies, else (nil, why, false). A bundle that doesn't verify could be a forgery or a trusted
// root this build lacks, so it counts as no signature; one that verifies but names another signer is a refusal.
func checkBundle(tr *root.TrustedRoot, s Signature) ([]byte, string, bool) {
	data, err := base64.StdEncoding.DecodeString(s.Manifest)
	if err != nil {
		return nil, "its signed manifest is not base64", false
	}
	var b bundle.Bundle
	if err := b.UnmarshalJSON(s.Bundle); err != nil {
		return nil, "not a Sigstore bundle: " + err.Error(), false
	}
	v, err := verify.NewVerifier(tr, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	if err != nil {
		return nil, err.Error(), false
	}
	res, err := v.Verify(&b, verify.NewPolicy(verify.WithArtifact(bytes.NewReader(data)), verify.WithoutIdentitiesUnsafe()))
	if err != nil {
		return nil, err.Error(), false
	}
	if res.Signature == nil || res.Signature.Certificate == nil {
		return nil, "the bundle has no signing certificate", false
	}
	c := res.Signature.Certificate
	if c.Extensions.Issuer != signerIssuer || (c.SubjectAlternativeName != signerIdentity &&
		(testSigningIdentity == "" || c.SubjectAlternativeName != testSigningIdentity)) {
		return data, fmt.Sprintf("its signature is by %s (%s), not paws-backend's signing workflow on main"+tampered,
			c.SubjectAlternativeName, c.Extensions.Issuer), true
	}
	return data, "", true
}

// checkManifest returns why a signed manifest doesn't vouch for fsys as name's files with this hash, or "".
func checkManifest(data []byte, name, hash string, fsys fs.FS) string {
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
