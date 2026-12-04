package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing/fstest"

	"github.com/websentry-ai/paws/internal/catalog"
	"github.com/websentry-ai/paws/internal/pack"
)

// The catalog lives on the paws backend. `paws add` asks it for the slice one name needs, search asks it for matches,
// and every skill install downloads the files by content hash, which pack checks before writing anything.

// maxSkillFiles bounds a skill download: the backend keeps skill directories up to 32 MB, base64 in JSON.
const maxSkillFiles = 48 << 20

// catalogAPI is the backend `add` and `search` ask: the one this machine logged in to, else the default portal.
// PAWS_PORTAL_API is ignored, as login ignores it, so a pasted variable can't install skills from another server's
// catalog; to use another portal's catalog, log in to it with `login --api`.
func catalogAPI() (string, error) {
	api := defaultCatalogAPI
	if c, err := loadCredentials(); err == nil && c != nil && c.API != "" {
		api = strings.TrimSuffix(c.API, "/")
	}
	if v := strings.TrimRight(os.Getenv("PAWS_PORTAL_API"), "/"); v != "" && v != api {
		envIgnored.Do(func() {
			fmt.Fprintf(os.Stderr, "paws: add and search ignore PAWS_PORTAL_API; to use the catalog at %s, run `%s login --api %s`\n", printable(v), cliName, printable(v))
		})
	}
	if _, err := checkPortalAPI(api); err != nil {
		return "", err
	}
	return api, nil
}

// envIgnored says once a run that PAWS_PORTAL_API was ignored. defaultCatalogAPI is the default portal; tests point it
// at their fake one.
var (
	envIgnored        sync.Once
	defaultCatalogAPI = defaultPortalAPI
)

// scanCatalogAPI is the backend a logged-out `scan` reads the catalog's triggers from: PAWS_PORTAL_API, else the
// default portal. A logged-out scan uploads nothing and installs nothing, so the variable only picks what it counts.
func scanCatalogAPI() (string, error) {
	api := defaultPortalAPI
	if v := os.Getenv("PAWS_PORTAL_API"); v != "" {
		api = strings.TrimRight(v, "/")
	}
	if _, err := checkPortalAPI(api); err != nil {
		return "", err
	}
	return api, nil
}

// fetchCatalog GETs a public catalog endpoint into out; limit bounds the body.
func fetchCatalog(ctx context.Context, rawURL string, limit int64, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	resp, err := portalClient.Do(req)
	if err != nil {
		return fmt.Errorf("the paws catalog is unreachable: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > limit {
		return fmt.Errorf("the paws catalog sent more than %d bytes", limit)
	}
	if resp.StatusCode == http.StatusNotFound {
		var e struct {
			Error string `json:"error"`
		}
		// Only the catalog's own "no such name" answer carries an error message; a proxy or an older backend that
		// lacks the route does not, and that is not a typo.
		return &catalogNotFound{err: portalError(resp.StatusCode, body), named: json.Unmarshal(body, &e) == nil && e.Error != ""}
	}
	if resp.StatusCode != http.StatusOK {
		return portalError(resp.StatusCode, body)
	}
	return json.Unmarshal(body, out)
}

// catalogNotFound is a 404 from the catalog. It prints as the portal error it wraps.
type catalogNotFound struct {
	err   error
	named bool // the body said which name was missing
}

func (e *catalogNotFound) Error() string { return e.err.Error() }

// unknownName is what `add` reports when the catalog has no pack, rule file or skill of that name.
type unknownName struct{ name string }

func (e *unknownName) Error() string {
	return fmt.Sprintf("No pack, rule file or skill named %s.", printable(e.name))
}

// remoteFile is a file as the backend sends it: base64, and whether it is a runnable script.
type remoteFile struct {
	Path string `json:"path"`
	Data string `json:"data"`
	Exec bool   `json:"exec"`
}

// addFiles puts files into m under dir, refusing a path that leaves it. A backslash, colon or NUL is refused too:
// Windows reads \ as a separator and C: as a drive, so a\..\..\x would leave the skill folder there.
func addFiles(m fstest.MapFS, dir string, files []remoteFile) error {
	for _, f := range files {
		clean := path.Clean(f.Path)
		if f.Path == "" || clean != f.Path || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") ||
			strings.ContainsAny(f.Path, "\\:\x00") {
			return fmt.Errorf("the paws catalog sent a bad file path %q", printable(f.Path))
		}
		data, err := base64.StdEncoding.DecodeString(f.Data)
		if err != nil {
			return fmt.Errorf("%s: %w", printable(f.Path), err)
		}
		mode := fs.FileMode(0o644)
		if f.Exec {
			mode = 0o755
		}
		m[path.Join(dir, clean)] = &fstest.MapFile{Data: data, Mode: mode}
	}
	return nil
}

// skillFilesFrom returns pack.SkillFiles for one backend: GET /skill-files/<hash>.
func skillFilesFrom(api string) func(ctx context.Context, hash string) (fs.FS, error) {
	return func(ctx context.Context, hash string) (fs.FS, error) {
		var got struct {
			Files []remoteFile `json:"files"`
		}
		if err := fetchCatalog(ctx, api+"/paws/v1/skill-files/"+url.PathEscape(hash), maxSkillFiles, &got); err != nil {
			return nil, err
		}
		m := fstest.MapFS{}
		if err := addFiles(m, ".", got.Files); err != nil {
			return nil, err
		}
		return m, nil
	}
}

// maxSkillSignatures bounds a signatures download: a manifest lists each file of a skill (up to 1000) with its sha256.
const maxSkillSignatures = 4 << 20

// skillSignaturesFrom returns pack.SkillSignatures for one backend: GET /skill-signatures/<hash>. A 404 (a backend from
// before catalog signing) is no signatures.
func skillSignaturesFrom(api string) func(ctx context.Context, hash string) ([]pack.Signature, error) {
	return func(ctx context.Context, hash string) ([]pack.Signature, error) {
		var got struct {
			Signatures []pack.Signature `json:"signatures"`
		}
		err := fetchCatalog(ctx, api+"/paws/v1/skill-signatures/"+url.PathEscape(hash), maxSkillSignatures, &got)
		var missing *catalogNotFound
		if errors.As(err, &missing) {
			return nil, nil
		}
		return got.Signatures, err
	}
}

// catalogText is a rule file or digest: its path under catalog/ and its text.
type catalogText struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

// catalogSlice is GET /catalog/source: what `paws add <name>` installs.
type catalogSlice struct {
	Packs []struct {
		Name string `json:"name"`
		Text string `json:"text"`
	} `json:"packs"`
	Bindings []catalogText `json:"bindings"`
	Digests  []catalogText `json:"digests"`
	Bundled  []struct {
		Dir         string `json:"dir"`
		ContentHash string `json:"content_hash"`
	} `json:"bundled"`
}

// The catalog paths paws-backend accepts in a push (catalog_store.py): <category>/<rule>.md,
// <category>/digests/<name>.md and <category>/skills/<skill>.
var (
	bindingPathRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9.-]*\.md$`)
	digestPathRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/digests/[a-z0-9][a-z0-9.-]*\.md$`)
	bundledDirRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/skills/[a-z0-9][a-z0-9-]*$`)
)

// addText puts a rule file or digest into m under catalog/, refusing a path re doesn't allow.
func addText(m fstest.MapFS, t catalogText, re *regexp.Regexp) error {
	if !re.MatchString(t.Path) {
		return fmt.Errorf("the paws catalog sent a bad file path %q", printable(t.Path))
	}
	m[path.Join("catalog", t.Path)] = &fstest.MapFile{Data: []byte(t.Text), Mode: 0o644}
	return nil
}

// remoteCatalog builds, from the backend, a catalog holding just what these names need: each pack or rule file
// named, every rule file of the skills they involve with their digests, and those skills' bundled files. It is validated like a
// catalog on disk.
func remoteCatalog(api string, names []string) (*catalog.Catalog, error) {
	m := fstest.MapFS{}
	bundled := map[string]string{} // skill folder -> the hash its files came from
	for _, name := range names {
		var s catalogSlice
		if err := fetchCatalog(portalCtx, api+"/paws/v1/catalog/source?name="+url.QueryEscape(name), maxPortalResponse, &s); err != nil {
			var missing *catalogNotFound
			if errors.As(err, &missing) && missing.named {
				return nil, &unknownName{name: name}
			}
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		for _, p := range s.Packs {
			if !catalog.ValidSkillName(p.Name) {
				return nil, fmt.Errorf("the paws catalog sent a bad pack name %q", printable(p.Name))
			}
			m["packs/"+p.Name+".yaml"] = &fstest.MapFile{Data: []byte(p.Text), Mode: 0o644}
		}
		// The paths the backend allows: a rule file or digest can't land in a skill's folder, where it would be
		// installed as one of the skill's files without the skill's hash and signature check.
		for _, b := range s.Bindings {
			if err := addText(m, b, bindingPathRe); err != nil {
				return nil, err
			}
		}
		for _, d := range s.Digests {
			if err := addText(m, d, digestPathRe); err != nil {
				return nil, err
			}
		}
		for _, b := range s.Bundled {
			if !bundledDirRe.MatchString(b.Dir) {
				return nil, fmt.Errorf("the paws catalog sent a bad skill directory %q", printable(b.Dir))
			}
			// Each name asks separately, so a folder can come twice. Two versions copied into one folder would be a
			// mix no signature covers.
			if h, ok := bundled[b.Dir]; ok {
				if h != b.ContentHash {
					return nil, fmt.Errorf("the paws catalog sent two versions of %s; refusing to install", printable(b.Dir))
				}
				continue
			}
			bundled[b.Dir] = b.ContentHash
			// A skill Unbound wrote comes by its hash, like any other skill, and must hash to it.
			files, err := skillFilesFor(api)(portalCtx, b.ContentHash)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", printable(b.Dir), err)
			}
			if got, err := pack.HashSkill(files); err != nil || got != b.ContentHash {
				return nil, fmt.Errorf("the files of %s don't hash to the catalog's %q; refusing to install", printable(b.Dir), printable(b.ContentHash))
			}
			if err := pack.VerifySkill(portalCtx, path.Base(b.Dir), b.ContentHash, files); err != nil {
				return nil, err
			}
			if err := copyInto(m, path.Join("catalog", b.Dir), files); err != nil {
				return nil, err
			}
		}
	}
	c, probs := catalog.ValidateFS(m, "paws catalog")
	if len(probs) > 0 {
		return nil, fmt.Errorf("the paws catalog sent a catalog with problems: %v", probs[0])
	}
	return c, nil
}

// copyInto puts every file of fsys into m under dir, keeping its mode.
func copyInto(m fstest.MapFS, dir string, fsys fs.FS) error {
	return fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		m[path.Join(dir, p)] = &fstest.MapFile{Data: data, Mode: info.Mode()}
		return nil
	})
}

// catalogRow is one search result from GET /catalog/skills.
type catalogRow struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category"`
	Add         string `json:"add"`
}

func searchCatalog(api, query string) ([]catalogRow, int, error) {
	var page struct {
		Skills []catalogRow `json:"skills"`
		Total  int          `json:"total"`
	}
	err := fetchCatalog(portalCtx, api+"/paws/v1/catalog/skills?limit=20&q="+url.QueryEscape(query), maxPortalResponse, &page)
	return page.Skills, page.Total, err
}

// addTargets are the names in a skill's install command that `add` accepts: a pack such as "writing" or a rule file
// such as "testing/tdd". Flags and their values (--pick group=option) are not names. The skill's own name is not
// one either: `add humanizer` fails where the listing's command is `add writing`.
func addTargets(add string) []string {
	var out []string
	words := strings.Fields(strings.TrimPrefix(add, cliName+" add"))
	for i := 0; i < len(words); i++ {
		switch w := words[i]; {
		case w == "--pick":
			i++
		case strings.HasPrefix(w, "-"), strings.Contains(w, "="):
		default:
			out = append(out, w)
		}
	}
	return out
}

// catalogNames lists every name `add` accepts that the catalog listing shows: the targets of each skill's install
// command. It pages through the listing.
func catalogNames(api string) ([]string, error) {
	seen := map[string]bool{}
	var names []string
	offset := 0
	for page := 0; page < 20; page++ {
		var rows struct {
			Skills     []catalogRow `json:"skills"`
			NextOffset *int         `json:"next_offset"`
		}
		if err := fetchCatalog(portalCtx, fmt.Sprintf("%s/paws/v1/catalog/skills?limit=50&offset=%d", api, offset), maxPortalResponse, &rows); err != nil {
			return names, err
		}
		for _, r := range rows.Skills {
			for _, n := range addTargets(r.Add) {
				if !seen[n] {
					seen[n] = true
					names = append(names, n)
				}
			}
		}
		if rows.NextOffset == nil {
			return names, nil
		}
		offset = *rows.NextOffset
	}
	return names, errors.New("the catalog listing is longer than 20 pages") // suggestions from part of it could miss the nearest name
}

// closestNames gives up to three of names within a small edit distance of name, nearest first.
func closestNames(name string, names []string) []string {
	name = strings.ToLower(name)
	limit := max(2, len(name)/3)
	type hit struct {
		name string
		dist int
	}
	var hits []hit
	for _, n := range names {
		if d := editDistance(name, strings.ToLower(n)); d <= limit {
			hits = append(hits, hit{n, d})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].dist != hits[j].dist {
			return hits[i].dist < hits[j].dist
		}
		return hits[i].name < hits[j].name
	})
	var out []string
	for i := 0; i < len(hits) && i < 3; i++ {
		out = append(out, hits[i].name)
	}
	return out
}

// editDistance is the Levenshtein distance between a and b, counted in bytes.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// skillFilesFor and skillSignaturesFor give the skill-file and signature sources for a backend; tests replace them.
var (
	skillFilesFor      = skillFilesFrom
	skillSignaturesFor = skillSignaturesFrom
)

// useSkillFiles makes skill installs download their files, and the catalog's signatures of them, from this backend.
func useSkillFiles(api string) {
	pack.SkillFiles = skillFilesFor(api)
	pack.SkillSignatures = skillSignaturesFor(api)
}
