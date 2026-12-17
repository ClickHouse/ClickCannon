// Package specsync turns the upstream OpenTelemetry definitions into otelsim's
// catalog. It is the only part of otelsim that talks to the network, and it is
// only ever run by cmd/otelsim-sync (by a developer or a scheduled CI job),
// never by the generator itself.
//
// Upstream inputs:
//
//   - semantic-conventions: the resolved registry (registry-dev.yaml) attached
//     to each release from v1.46.0 on. "Resolved" means every `extends` and
//     `ref` is already expanded, so no Weaver install is needed.
//   - semantic-conventions-genai: the same, for the GenAI/MCP conventions that
//     moved out of the core registry in v1.42.
//   - opentelemetry-collector-contrib: every receiver's and scraper's
//     metadata.yaml at a release tag. This is where product metrics live
//     (PostgreSQL, Kafka, host, Kubernetes, ...).
package specsync

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Upstream repositories.
const (
	RepoSemconv = "open-telemetry/semantic-conventions"
	RepoGenAI   = "open-telemetry/semantic-conventions-genai"
	RepoContrib = "open-telemetry/opentelemetry-collector-contrib"
)

// Options selects what to fetch. A version of "" or "latest" resolves to the
// newest GitHub release.
type Options struct {
	SemconvVersion string
	GenAIVersion   string
	ContribVersion string

	// Offline inputs. When set, nothing is downloaded for that source and the
	// matching *Version must name the version the files came from.
	SemconvFile string // path to a resolved registry-dev.yaml
	GenAIFile   string // path to a resolved registry-dev.yaml
	ContribDir  string // path to a directory tree holding receiver/**/metadata.yaml

	// SkipGenAI leaves the GenAI registry out entirely.
	SkipGenAI bool

	// Token is an optional GitHub token (raises API rate limits).
	Token string

	HTTP *http.Client
	Logf func(format string, args ...any)
}

// File is one upstream file held in memory.
type File struct {
	Path string // path relative to the repository root
	Data []byte
}

// Inputs is everything fetched, ready to parse.
type Inputs struct {
	Semconv Fetched   // single file: the resolved registry
	GenAI   *Fetched  // nil when skipped
	Contrib Fetched   // many files: receiver metadata.yaml
	At      time.Time // when the fetch happened
}

// Fetched is one source at one version.
type Fetched struct {
	Repo    string
	Version string
	URL     string
	SHA256  string
	Files   []File
}

func (o *Options) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

func (o *Options) client() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return &http.Client{Timeout: 10 * time.Minute}
}

// Fetch downloads (or reads) every input.
func Fetch(ctx context.Context, o Options) (*Inputs, error) {
	in := &Inputs{At: time.Now().UTC()}

	sem, err := fetchRegistry(ctx, &o, RepoSemconv, o.SemconvVersion, o.SemconvFile)
	if err != nil {
		return nil, fmt.Errorf("semantic-conventions: %w", err)
	}
	in.Semconv = *sem

	if !o.SkipGenAI {
		gen, err := fetchRegistry(ctx, &o, RepoGenAI, o.GenAIVersion, o.GenAIFile)
		if err != nil {
			return nil, fmt.Errorf("semantic-conventions-genai: %w", err)
		}
		in.GenAI = gen
	}

	con, err := fetchContrib(ctx, &o)
	if err != nil {
		return nil, fmt.Errorf("collector-contrib: %w", err)
	}
	in.Contrib = *con
	return in, nil
}

func fetchRegistry(ctx context.Context, o *Options, repo, version, file string) (*Fetched, error) {
	if file != "" {
		if version == "" || version == "latest" {
			return nil, errors.New("a version must be given alongside a local registry file")
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		return &Fetched{Repo: repo, Version: version, URL: "file://" + file, SHA256: sum(data),
			Files: []File{{Path: "registry-dev.yaml", Data: data}}}, nil
	}

	tag, err := resolveVersion(ctx, o, repo, version)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("https://github.com/%s/releases/download/%s/registry-dev.yaml", repo, tag)
	o.logf("fetching %s", url)
	data, err := get(ctx, o, url)
	if err != nil {
		return nil, fmt.Errorf("%w (resolved registries are attached to releases from semantic-conventions v1.46.0 on)", err)
	}
	return &Fetched{Repo: repo, Version: tag, URL: url, SHA256: sum(data),
		Files: []File{{Path: "registry-dev.yaml", Data: data}}}, nil
}

func fetchContrib(ctx context.Context, o *Options) (*Fetched, error) {
	if o.ContribDir != "" {
		if o.ContribVersion == "" || o.ContribVersion == "latest" {
			return nil, errors.New("a version must be given alongside a local contrib directory")
		}
		var files []File
		root := o.ContribDir
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || d.Name() != "metadata.yaml" {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if !strings.HasPrefix(rel, "receiver/") {
				// Allow pointing straight at the receiver/ directory.
				rel = "receiver/" + rel
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files = append(files, File{Path: rel, Data: data})
			return nil
		})
		if err != nil {
			return nil, err
		}
		sortFiles(files)
		return &Fetched{Repo: RepoContrib, Version: o.ContribVersion, URL: "file://" + root,
			SHA256: sumFiles(files), Files: files}, nil
	}

	tag, err := resolveVersion(ctx, o, RepoContrib, o.ContribVersion)
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("https://codeload.github.com/%s/tar.gz/refs/tags/%s", RepoContrib, tag)
	o.logf("fetching %s (streaming, keeping receiver/**/metadata.yaml)", url)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	auth(req, o)
	resp, err := o.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	var files []File
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		// Strip the "<repo>-<tag>/" prefix GitHub adds.
		name := h.Name
		if i := strings.IndexByte(name, '/'); i >= 0 {
			name = name[i+1:]
		}
		if !strings.HasPrefix(name, "receiver/") || filepath.Base(name) != "metadata.yaml" {
			continue
		}
		if h.Size > 8<<20 {
			return nil, fmt.Errorf("%s is unexpectedly large (%d bytes)", name, h.Size)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		files = append(files, File{Path: name, Data: data})
	}
	if len(files) == 0 {
		return nil, errors.New("no receiver metadata.yaml files found in the archive")
	}
	sortFiles(files)
	return &Fetched{Repo: RepoContrib, Version: tag, URL: url, SHA256: sumFiles(files), Files: files}, nil
}

// resolveVersion maps ""/"latest" to the newest release tag.
func resolveVersion(ctx context.Context, o *Options, repo, version string) (string, error) {
	if version != "" && version != "latest" {
		if !strings.HasPrefix(version, "v") {
			version = "v" + version
		}
		return version, nil
	}
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	data, err := get(ctx, o, url)
	if err != nil {
		return "", err
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(data, &rel); err != nil {
		return "", fmt.Errorf("parsing %s: %w", url, err)
	}
	if rel.TagName == "" {
		return "", fmt.Errorf("%s: no tag_name in response", url)
	}
	o.logf("%s latest release is %s", repo, rel.TagName)
	return rel.TagName, nil
}

func get(ctx context.Context, o *Options, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	auth(req, o)
	resp, err := o.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 256<<20))
}

func auth(req *http.Request, o *Options) {
	req.Header.Set("User-Agent", "otelsim-sync")
	// Only GitHub's own hosts get the token.
	if o.Token != "" && (req.URL.Host == "api.github.com" || req.URL.Host == "codeload.github.com" || req.URL.Host == "github.com") {
		req.Header.Set("Authorization", "Bearer "+o.Token)
	}
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// sumFiles hashes path + content of every file, in path order, so the digest
// only changes when the definitions do (not when GitHub repacks the archive).
func sumFiles(files []File) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s\x00%d\x00", f.Path, len(f.Data))
		h.Write(f.Data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sortFiles(files []File) {
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
}
