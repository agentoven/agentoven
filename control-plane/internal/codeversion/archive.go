// Package codeversion keeps an agent's code as versions (ADR-0064 part 4).
//
// Deploy makes a version, not a running process: the code is checked, normalised and stored under the digest of
// its content, and its manifest (agentoven.yaml) says how to start it and which variables it needs. A run pins
// the version it started on; a version is kept until nothing refers to it.
package codeversion

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Limits on one version's code.
const (
	MaxArchiveBytes   = 50 << 20  // the upload, compressed
	MaxExtractedBytes = 200 << 20 // the code, uncompressed
	MaxFiles          = 10000
)

// ManifestNames are the files at the root of the code that hold its manifest, in the order they are looked for.
var ManifestNames = []string{"agentoven.yaml", "agentoven.yml", "agentoven.json"}

// Manifest is what the code says about itself.
type Manifest struct {
	// Entry is what a worker runs (ADR-0064 part 7): "module:attribute" in the code's folder, for example
	// "agent:graph" (a LangGraph graph) or "agent:run" (a function from the input to the answer).
	Entry string `json:"entry,omitempty" yaml:"entry"`
	// Entrypoint is the command that starts the agent as its own process (the older way), run in the code's folder.
	Entrypoint string `json:"entrypoint,omitempty" yaml:"entrypoint"`
	// Framework names the runtime the code uses (langgraph, langchain, deepagents, crewai, custom).
	Framework string             `json:"framework,omitempty" yaml:"framework"`
	Variables []DeclaredVariable `json:"variables,omitempty" yaml:"variables"`
}

// DeclaredVariable is a variable the code reads from its environment.
type DeclaredVariable struct {
	Name        string `json:"name" yaml:"name"`
	Secret      bool   `json:"secret,omitempty" yaml:"secret"`
	Required    bool   `json:"required,omitempty" yaml:"required"`
	Description string `json:"description,omitempty" yaml:"description"`
}

// File is one file of a version's code.
type File struct {
	Path string
	Mode int64 // 0o755 for an executable, else 0o644
	Data []byte
}

// Code is a version's files, checked and in a fixed order.
type Code struct {
	Files    []File
	Manifest Manifest
	Size     int64
}

// Refusals. Each is shown to the person deploying.
var (
	ErrTooLarge     = errors.New("the code is too large (at most 50 MiB compressed, 200 MiB uncompressed, 10,000 files)")
	ErrNotArchive   = errors.New("the upload is not a gzip-compressed tar archive")
	ErrEmpty        = errors.New("the code has no files")
	ErrLink         = errors.New("the code contains a link or a special file; only regular files and folders are taken")
	ErrBadPath      = errors.New("the code contains a path outside its own folder")
	ErrManifest     = errors.New("agentoven.yaml is not valid")
	varName         = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)
	entryPattern    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]{0,127}:[A-Za-z_][A-Za-z0-9_.]{0,127}$`)
	knownFrameworks = map[string]bool{"": true, "langgraph": true, "langchain": true, "deepagents": true, "crewai": true, "custom": true}
)

// ReadArchive checks a gzip-compressed tar archive and returns its code. Links, devices and paths that leave the
// archive are refused; a single top-level folder (as `tar czf x.tgz mydir` makes) is stripped.
func ReadArchive(r io.Reader) (*Code, error) {
	limited := &io.LimitedReader{R: r, N: MaxArchiveBytes + 1}
	zr, err := gzip.NewReader(limited)
	if err != nil {
		return nil, ErrNotArchive
	}
	tr := tar.NewReader(zr)
	var files []File
	var total int64
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if limited.N <= 0 {
				return nil, ErrTooLarge
			}
			return nil, ErrNotArchive
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeXGlobalHeader, tar.TypeXHeader:
			continue
		case tar.TypeReg, tar.TypeRegA:
		default:
			return nil, ErrLink
		}
		p, ok := cleanPath(hdr.Name)
		if !ok {
			return nil, ErrBadPath
		}
		if hasGitSegment(p) || isOSClutter(p) {
			continue // a repository's own data, or a desktop's metadata files, are not code
		}
		if hdr.Size < 0 || total+hdr.Size > MaxExtractedBytes || len(files) >= MaxFiles {
			return nil, ErrTooLarge
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil || int64(len(data)) != hdr.Size {
			return nil, ErrNotArchive
		}
		total += hdr.Size
		if seen[p] {
			return nil, fmt.Errorf("the code has %s twice", p)
		}
		seen[p] = true
		mode := int64(0o644)
		if hdr.Mode&0o111 != 0 {
			mode = 0o755
		}
		files = append(files, File{Path: p, Mode: mode, Data: data})
	}
	if limited.N <= 0 {
		return nil, ErrTooLarge
	}
	if len(files) == 0 {
		return nil, ErrEmpty
	}
	files = stripCommonFolder(files)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	c := &Code{Files: files, Size: total}
	m, err := parseManifest(files)
	if err != nil {
		return nil, err
	}
	c.Manifest = m
	return c, nil
}

// isOSClutter is a file a desktop leaves beside code: macOS resource forks (._name) and folder settings.
func isOSClutter(p string) bool {
	base := path.Base(p)
	return strings.HasPrefix(base, "._") || base == ".DS_Store" || base == "Thumbs.db"
}

func hasGitSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

func cleanPath(name string) (string, bool) {
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(name, "/") || strings.Contains(name, "\x00") {
		return "", false
	}
	p := path.Clean(name)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
		return "", false
	}
	return strings.TrimPrefix(p, "./"), true
}

// stripCommonFolder removes a single folder every file sits in, unless that folder holds the manifest's
// siblings already (a manifest at the true root wins).
func stripCommonFolder(files []File) []File {
	for _, f := range files {
		for _, m := range ManifestNames {
			if f.Path == m {
				return files
			}
		}
	}
	first := strings.SplitN(files[0].Path, "/", 2)
	if len(first) < 2 {
		return files
	}
	prefix := first[0] + "/"
	for _, f := range files {
		if !strings.HasPrefix(f.Path, prefix) {
			return files
		}
	}
	out := make([]File, len(files))
	for i, f := range files {
		out[i] = File{Path: strings.TrimPrefix(f.Path, prefix), Mode: f.Mode, Data: f.Data}
	}
	return out
}

func parseManifest(files []File) (Manifest, error) {
	var m Manifest
	for _, name := range ManifestNames {
		for _, f := range files {
			if f.Path != name {
				continue
			}
			var err error
			if strings.HasSuffix(name, ".json") {
				err = json.Unmarshal(f.Data, &m)
			} else {
				err = yaml.Unmarshal(f.Data, &m)
			}
			if err != nil {
				return Manifest{}, fmt.Errorf("%w: %v", ErrManifest, err)
			}
			return m, validManifest(m)
		}
	}
	return m, nil // no manifest: an entrypoint must then be set on the agent
}

func validManifest(m Manifest) error {
	if !knownFrameworks[strings.ToLower(m.Framework)] {
		return fmt.Errorf("%w: framework %q is not one of langgraph, langchain, deepagents, crewai, custom", ErrManifest, m.Framework)
	}
	if m.Entry != "" && !entryPattern.MatchString(m.Entry) {
		return fmt.Errorf("%w: entry %q must be module:attribute, for example agent:graph", ErrManifest, m.Entry)
	}
	if len(m.Entrypoint) > 512 || strings.ContainsAny(m.Entrypoint, "\r\n") {
		return fmt.Errorf("%w: the entrypoint is one line of at most 512 characters", ErrManifest)
	}
	seen := map[string]bool{}
	for _, v := range m.Variables {
		if !varName.MatchString(v.Name) {
			return fmt.Errorf("%w: variable name %q must be upper case letters, digits and _ (at most 64)", ErrManifest, v.Name)
		}
		if seen[v.Name] {
			return fmt.Errorf("%w: variable %s is declared twice", ErrManifest, v.Name)
		}
		seen[v.Name] = true
	}
	return nil
}

// Digest identifies the code by its content: the same files give the same digest however they were archived.
func (c *Code) Digest() string {
	h := sha256.New()
	for _, f := range c.Files {
		fmt.Fprintf(h, "%s\x00%o\x00%d\x00", f.Path, f.Mode, len(f.Data))
		h.Write(f.Data)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Archive writes the code as a normalised tar.gz: fixed order, no times or owners.
func (c *Code) Archive() ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, f := range c.Files {
		if err := tw.WriteHeader(&tar.Header{Name: f.Path, Mode: f.Mode, Size: int64(len(f.Data)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ExtractTo writes the code into dir, which must exist and be empty. Files are read-only for the worker: the
// version's folder is its code, not its scratch space.
func (c *Code) ExtractTo(dir string) error {
	for _, f := range c.Files {
		target := filepath.Join(dir, filepath.FromSlash(f.Path))
		if rel, err := filepath.Rel(dir, target); err != nil || strings.HasPrefix(rel, "..") {
			return ErrBadPath
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o444)
		if f.Mode&0o111 != 0 {
			mode = 0o555
		}
		if err := os.WriteFile(target, f.Data, mode); err != nil {
			return err
		}
	}
	return nil
}

// FromDir reads a folder as code (the CLI's `deploy ./dir` uses the same rules through an archive; this is
// for tests and the git source).
func FromDir(dir string) (*Code, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if info.IsDir() {
			if rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return ErrLink
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: int64(info.Mode().Perm()), Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return ReadArchive(&buf)
}
