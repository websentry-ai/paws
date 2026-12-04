package pack

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// signer is a software key standing in for the KMS one.
type signer struct {
	key *ecdsa.PrivateKey
	id  string
}

func newSigner(t *testing.T) signer {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	return signer{key: k, id: hex.EncodeToString(sum[:])[:16]}
}

func (s signer) pem(t *testing.T) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&s.key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// sign signs data as KMS does (ECDSA_SHA_256, DER).
func (s signer) sign(t *testing.T, data []byte) Signature {
	t.Helper()
	sum := sha256.Sum256(data)
	sig, err := ecdsa.SignASN1(rand.Reader, s.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return Signature{KeyID: s.id, Manifest: base64.StdEncoding.EncodeToString(data), Signature: base64.StdEncoding.EncodeToString(sig)}
}

// manifestOf is the manifest the signing workflow writes for fsys as skill name (field order doesn't matter: paws
// verifies the bytes it is sent, then reads them).
func manifestOf(t *testing.T, name string, fsys fs.FS, change func(*manifest)) []byte {
	t.Helper()
	hash, err := HashSkill(fsys)
	if err != nil {
		t.Fatal(err)
	}
	m := manifest{V: manifestVersion, Type: manifestType, Skill: name, ContentHash: hash}
	files, _ := skillFiles(fsys)
	for _, p := range files {
		data, _ := fs.ReadFile(fsys, p)
		st, _ := fs.Stat(fsys, p)
		sum := sha256.Sum256(data)
		m.Files = append(m.Files, manifestFile{Path: p, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)), Exec: st.Mode().Perm()&0o111 != 0})
	}
	if change != nil {
		change(&m)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// trust makes this test's build trust keys, and the backend serve sigs.
func trust(t *testing.T, pems []string, sigs ...Signature) {
	t.Helper()
	origKeys, origSigs := signingKeys, SkillSignatures
	signingKeys = pems
	SkillSignatures = func(context.Context, string) ([]Signature, error) { return sigs, nil }
	t.Cleanup(func() { signingKeys, SkillSignatures = origKeys, origSigs })
}

func requireSigned(t *testing.T) { t.Setenv("PAWS_REQUIRE_SIGNED_SKILLS", "1") }

var tidy = fstest.MapFS{
	"SKILL.md":       {Data: []byte("---\nname: tidy\n---\nShort sentences.\n"), Mode: 0o644},
	"scripts/run.sh": {Data: []byte("#!/bin/sh\necho tidy\n"), Mode: 0o755},
}

func tidyHash(t *testing.T) string {
	t.Helper()
	h, err := HashSkill(tidy)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func wantRefused(t *testing.T, err error, reason string) {
	t.Helper()
	var se *SignatureError
	if !errors.As(err, &se) || !strings.Contains(se.Reason, reason) {
		t.Fatalf("want a refusal saying %q, got %v", reason, err)
	}
}

func TestSignedSkillPasses(t *testing.T) {
	k := newSigner(t)
	trust(t, []string{k.pem(t)}, k.sign(t, manifestOf(t, "tidy", tidy, nil)))
	requireSigned(t)
	if err := VerifySkill(context.Background(), "tidy", tidyHash(t), tidy); err != nil {
		t.Fatal(err)
	}
}

// The rollout: until signatures are required, a version with no signature by a trusted key installs as before.
func TestUnsignedSkillPassesUntilSignaturesAreRequired(t *testing.T) {
	k, other := newSigner(t), newSigner(t)
	for name, sigs := range map[string][]Signature{
		"none":              nil,
		"an unknown key":    {other.sign(t, manifestOf(t, "tidy", tidy, nil))},
		"an unknown key id": {{KeyID: "0000000000000000", Manifest: "e30=", Signature: "MAA="}},
		"no source at all":  nil, // SkillSignatures nil below
	} {
		t.Run(name, func(t *testing.T) {
			trust(t, []string{k.pem(t)}, sigs...)
			if name == "no source at all" {
				SkillSignatures = nil
			}
			if err := VerifySkill(context.Background(), "tidy", tidyHash(t), tidy); err != nil {
				t.Fatalf("rollout: %v", err)
			}
			requireSigned(t)
			wantRefused(t, VerifySkill(context.Background(), "tidy", tidyHash(t), tidy), "not signed by Unbound's catalog key")
		})
	}
}

// A failed signature read (not the 404 of an older backend, which is no signatures) could hide a bad signature, so
// it is refused once the build trusts a key. With no key, as in releases before the KMS key exists, it is ignored.
func TestSignatureReadErrorIsRefusedOnceAKeyIsTrusted(t *testing.T) {
	failing := func(context.Context, string) ([]Signature, error) { return nil, errors.New("HTTP 502") }
	trust(t, nil)
	SkillSignatures = failing
	if err := VerifySkill(context.Background(), "tidy", tidyHash(t), tidy); err != nil {
		t.Fatalf("no trusted key: %v", err)
	}
	requireSigned(t)
	wantRefused(t, VerifySkill(context.Background(), "tidy", tidyHash(t), tidy), "could not read its catalog signature")

	t.Setenv("PAWS_REQUIRE_SIGNED_SKILLS", "")
	k := newSigner(t)
	trust(t, []string{k.pem(t)})
	SkillSignatures = failing
	wantRefused(t, VerifySkill(context.Background(), "tidy", tidyHash(t), tidy), "could not read its catalog signature: HTTP 502")
}

// A signature by a trusted key that doesn't vouch for these exact files is refused even during the rollout.
func TestBadSignatureByATrustedKeyIsAlwaysRefused(t *testing.T) {
	k := newSigner(t)
	good := manifestOf(t, "tidy", tidy, nil)
	forged := k.sign(t, good)
	forged.Manifest = base64.StdEncoding.EncodeToString(manifestOf(t, "tidy", tidy, func(m *manifest) { m.Files[0].Size++ }))
	cases := map[string]struct {
		sig    Signature
		reason string
	}{
		"bytes it didn't sign": {forged, "does not verify"},
		"not base64":           {Signature{KeyID: k.id, Manifest: "***", Signature: "***"}, "not valid base64"},
		"another skill":        {k.sign(t, manifestOf(t, "other", tidy, nil)), "its signature is for other"},
		"another hash":         {k.sign(t, manifestOf(t, "tidy", tidy, func(m *manifest) { m.ContentHash = "sha256:" + strings.Repeat("0", 64) })), "its signature is for tidy sha256:000"},
		"another exec bit":     {k.sign(t, manifestOf(t, "tidy", tidy, func(m *manifest) { m.Files[1].Exec = false })), "scripts/run.sh has another executable bit"},
		"a file left out":      {k.sign(t, manifestOf(t, "tidy", tidy, func(m *manifest) { m.Files = m.Files[:1] })), "1 files signed, 2 downloaded"},
		"a file renamed":       {k.sign(t, manifestOf(t, "tidy", tidy, func(m *manifest) { m.Files[1].Path = "scripts/other.sh" })), "scripts/run.sh is not signed"},
		"a file changed":       {k.sign(t, manifestOf(t, "tidy", tidy, func(m *manifest) { m.Files[0].SHA256 = strings.Repeat("0", 64) })), "SKILL.md differs"},
		"another manifest":     {k.sign(t, manifestOf(t, "tidy", tidy, func(m *manifest) { m.Type = "something-else" })), "not a paws skill version manifest"},
		"not JSON":             {k.sign(t, []byte("not json")), "not a paws skill version manifest"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			trust(t, []string{k.pem(t)}, c.sig)
			wantRefused(t, VerifySkill(context.Background(), "tidy", tidyHash(t), tidy), c.reason)
		})
	}
}

// While a key rotates, a version carries both keys' signatures; a build that trusts only one of them installs it.
func TestOneGoodSignatureAmongOthersPasses(t *testing.T) {
	old, next := newSigner(t), newSigner(t)
	m := manifestOf(t, "tidy", tidy, nil)
	trust(t, []string{old.pem(t)}, next.sign(t, m), old.sign(t, m))
	requireSigned(t)
	if err := VerifySkill(context.Background(), "tidy", tidyHash(t), tidy); err != nil {
		t.Fatal(err)
	}
}

func TestABrokenBuiltInKeyRefusesEverything(t *testing.T) {
	trust(t, []string{"not a key"})
	wantRefused(t, VerifySkill(context.Background(), "tidy", tidyHash(t), tidy), "not PEM")
	orig := testSigningKeys
	t.Cleanup(func() { testSigningKeys = orig })
	signingKeys, testSigningKeys = nil, "!!"
	wantRefused(t, VerifySkill(context.Background(), "tidy", tidyHash(t), tidy), "not base64")
}

// testSigningKeys (set with -ldflags -X in a test build) adds a key the same way the built-in list does.
func TestTestBuildKey(t *testing.T) {
	k := newSigner(t)
	der, _ := x509.MarshalPKIXPublicKey(&k.key.PublicKey)
	trust(t, nil, k.sign(t, manifestOf(t, "tidy", tidy, nil)))
	orig := testSigningKeys
	t.Cleanup(func() { testSigningKeys = orig })
	testSigningKeys = " " + base64.StdEncoding.EncodeToString(der) + " ,"
	requireSigned(t)
	if err := VerifySkill(context.Background(), "tidy", tidyHash(t), tidy); err != nil {
		t.Fatal(err)
	}
}

// testdata/signed_skill.json was signed by paws-backend's manifest code (paws_portal/catalog_signing.py), which
// checks the same file: the two sides agree on the format.
func TestTheBackendsManifestVerifies(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "signed_skill.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vec struct {
		PublicKey   string `json:"public_key"`
		KeyID       string `json:"key_id"`
		Skill       string `json:"skill"`
		ContentHash string `json:"content_hash"`
		Manifest    string `json:"manifest"`
		Signature   string `json:"signature"`
		Files       []struct {
			Path string `json:"path"`
			Data string `json:"data"`
			Exec bool   `json:"exec"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &vec); err != nil {
		t.Fatal(err)
	}
	fsys := fstest.MapFS{}
	for _, f := range vec.Files {
		b, _ := base64.StdEncoding.DecodeString(f.Data)
		mode := fs.FileMode(0o644)
		if f.Exec {
			mode = 0o755
		}
		fsys[f.Path] = &fstest.MapFile{Data: b, Mode: mode}
	}
	der, _ := base64.StdEncoding.DecodeString(vec.PublicKey)
	orig := testSigningKeys
	t.Cleanup(func() { testSigningKeys = orig })
	trust(t, nil, Signature{KeyID: vec.KeyID, Manifest: vec.Manifest, Signature: vec.Signature})
	testSigningKeys = base64.StdEncoding.EncodeToString(der)
	requireSigned(t)
	if h, _ := HashSkill(fsys); h != vec.ContentHash {
		t.Fatalf("hash %s, vector says %s", h, vec.ContentHash)
	}
	if err := VerifySkill(context.Background(), vec.Skill, vec.ContentHash, fsys); err != nil {
		t.Fatal(err)
	}
}

// Every install path checks signatures: paws add's upstream skills here, the portal and bundled ones in cli.
func TestAddRefusesAnUnsignedSkillWhenRequired(t *testing.T) {
	c := fetchedCatalog(t)
	tg := ProjectTarget(t.TempDir())
	k := newSigner(t)
	trust(t, []string{k.pem(t)})
	requireSigned(t)
	pk, bindings, picks, _ := Resolve(c, "writing", nil, nil)
	_, err := Add(c, pk, bindings, picks, tg)
	wantRefused(t, err, "not signed")
	if !strings.Contains(err.Error(), "refusing to install humanizer: ") {
		t.Errorf("the error names the skill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tg.SkillsDir, "humanizer")); err == nil {
		t.Error("nothing may be installed")
	}
	if _, err := os.Stat(filepath.Join(tg.PacksDir, "writing")); err == nil {
		t.Error("bindings must not go live without their skill")
	}

	// Signed, it installs.
	repo, _ := goodHash(t)
	SkillSignatures = func(context.Context, string) ([]Signature, error) {
		return []Signature{k.sign(t, manifestOf(t, "humanizer", os.DirFS(repo), nil))}, nil
	}
	add(t, c, "writing", nil, tg)
	if _, err := os.Stat(filepath.Join(tg.SkillsDir, "humanizer", "SKILL.md")); err != nil {
		t.Fatalf("a signed skill installs: %v", err)
	}
}

func TestFetchSkillByHashRefusesABadSignature(t *testing.T) {
	k := newSigner(t)
	trust(t, []string{k.pem(t)}, k.sign(t, manifestOf(t, "other", tidy, nil)))
	orig := SkillFiles
	t.Cleanup(func() { SkillFiles = orig })
	SkillFiles = func(context.Context, string) (fs.FS, error) { return tidy, nil }
	dir := t.TempDir()
	f, outcome, err := FetchSkillByHash(context.Background(), dir, "tidy", "catalog:tidy", tidyHash(t))
	wantRefused(t, err, "its signature is for other")
	if f != nil || outcome != "" {
		t.Errorf("nothing to install: %v %q", f, outcome)
	}
	if _, err := os.Stat(filepath.Join(dir, "tidy")); err == nil {
		t.Error("nothing may be written")
	}
}
