package install

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// A Go implementation of the part of `npm install --global` that provider
// packages need: registry metadata, semver resolution, optional/platform
// dependencies, integrity-checked tarballs and bin links. No npm, node or git
// process is started. Lifecycle scripts are never executed (equivalent to
// --ignore-scripts); packages that need them must ship a runnable payload.

const (
	defaultNPMRegistry      = "https://registry.npmjs.org"
	maxReleaseManifestBytes = 8 * 1024
	maxReleaseTarballBytes  = 128 * 1024 * 1024
)

var (
	releaseManifestTimeout = 8 * time.Second
	releaseIdleTimeout     = 30 * time.Second
	releaseRepoPattern     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	stableReleaseVersion   = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	releaseCommitHex       = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	releaseSHA256Hex       = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// idleReader fails a transfer that delivers nothing for a whole period, so a
// stalled server cannot hold an installation (and its lock) forever.
type idleReader struct {
	io.Reader
	timer *time.Timer
	after time.Duration
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.after)
	}
	return n, err
}

// olderVersionError reports that the selected version is older than the
// installed one, for example when npm lags behind the GitHub release.
type olderVersionError struct{ selected, installed string }

func (e *olderVersionError) Error() string {
	return fmt.Sprintf("selected version %s is older than installed %s", e.selected, e.installed)
}

func refuseOlder(selected, installed string) error {
	s, ok := parseSemver(selected)
	i, known := parseSemver(installed)
	if ok && known && s.compare(i) < 0 {
		return &olderVersionError{selected, installed}
	}
	return nil
}

func installedNPMVersion(prefix, goos, name string) string {
	modules := filepath.Join(prefix, "lib", "node_modules")
	if goos == "windows" {
		modules = filepath.Join(prefix, "node_modules")
	}
	b, err := os.ReadFile(filepath.Join(modules, filepath.FromSlash(name), "package.json"))
	var v npmVersion
	if err != nil || json.Unmarshal(b, &v) != nil {
		return ""
	}
	return v.Version
}

type releaseTarballManifest struct {
	Version string `json:"version"`
	File    string `json:"file"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

func validateReleaseTarballManifest(meta releaseTarballManifest) error {
	if !stableReleaseVersion.MatchString(meta.Version) {
		return fmt.Errorf("invalid release manifest version %q", meta.Version)
	}
	if meta.File == "" || meta.File == "." || meta.File == ".." || !strings.HasSuffix(meta.File, ".tgz") || strings.ContainsAny(meta.File, `/\:`) || strings.Contains(meta.File, "..") {
		return fmt.Errorf("invalid release manifest file %q", meta.File)
	}
	if !releaseSHA256Hex.MatchString(meta.SHA256) {
		return fmt.Errorf("invalid release manifest sha256")
	}
	if meta.Size <= 0 || meta.Size > maxReleaseTarballBytes {
		return fmt.Errorf("invalid release manifest size %d", meta.Size)
	}
	if !releaseCommitHex.MatchString(meta.Commit) {
		return fmt.Errorf("invalid release manifest commit %q", meta.Commit)
	}
	if _, err := time.Parse(time.RFC3339Nano, meta.Date); err != nil {
		return fmt.Errorf("invalid release manifest date %q", meta.Date)
	}
	return nil
}

func secureDoWithTimeout(req *http.Request, timeout time.Duration) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return nil, fmt.Errorf("download requires HTTPS: %s", req.URL)
	}
	c := *client
	if c.Transport == nil {
		if t, ok := http.DefaultTransport.(*http.Transport); ok {
			cl := t.Clone()
			cl.DialContext = (&net.Dialer{Timeout: timeout}).DialContext
			cl.TLSHandshakeTimeout = timeout
			cl.ResponseHeaderTimeout = timeout
			c.Transport = cl
		}
	} else if t, ok := c.Transport.(*http.Transport); ok {
		cl := t.Clone()
		cl.DialContext = (&net.Dialer{Timeout: timeout}).DialContext
		cl.TLSHandshakeTimeout = timeout
		cl.ResponseHeaderTimeout = timeout
		c.Transport = cl
	}
	previous := c.CheckRedirect
	c.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if next.URL.Scheme != "https" {
			return fmt.Errorf("redirect requires HTTPS: %s", next.URL)
		}
		if previous != nil {
			return previous(next, via)
		}
		return nil
	}
	return c.Do(req)
}

func (c *npmClient) fetchReleaseTarballManifest(ctx context.Context, repo string) (releaseTarballManifest, bool, error) {
	var meta releaseTarballManifest
	if !releaseRepoPattern.MatchString(repo) {
		return meta, false, fmt.Errorf("invalid release repository %q", repo)
	}
	manifestURL := "https://github.com/" + repo + "/releases/latest/download/latest.json"
	mctx, cancel := context.WithTimeout(ctx, releaseManifestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(mctx, "GET", manifestURL, nil)
	if err != nil {
		return meta, false, err
	}
	req.Header.Set("User-Agent", "lminstall")
	resp, err := secureDoWithTimeout(req, releaseManifestTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return meta, false, err
		}
		if errors.Is(err, context.DeadlineExceeded) || downloadAvailabilityError(err) {
			return meta, true, err
		}
		return meta, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		statusErr := &downloadStatusError{URL: manifestURL, Status: resp.Status, Code: resp.StatusCode}
		fallback := resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return meta, fallback, statusErr
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseManifestBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return meta, false, err
		}
		if errors.Is(err, context.DeadlineExceeded) || downloadAvailabilityError(err) {
			return meta, true, err
		}
		return meta, false, err
	}
	if len(body) > maxReleaseManifestBytes {
		return meta, false, fmt.Errorf("release manifest %s exceeds %d bytes", manifestURL, maxReleaseManifestBytes)
	}
	if err = json.Unmarshal(body, &meta); err != nil {
		return meta, false, fmt.Errorf("invalid release manifest %s: %w", manifestURL, err)
	}
	if err = validateReleaseTarballManifest(meta); err != nil {
		return meta, false, fmt.Errorf("invalid release manifest %s: %w", manifestURL, err)
	}
	return meta, false, nil
}

func (c *npmClient) downloadReleaseTarball(ctx context.Context, repo string, meta releaseTarballManifest, dest string) error {
	tarballURL := "https://github.com/" + repo + "/releases/download/v" + meta.Version + "/" + meta.File
	dctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(dctx, "GET", tarballURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "lminstall")
	resp, err := secureDoWithTimeout(req, releaseManifestTimeout)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &downloadStatusError{URL: tarballURL, Status: resp.Status, Code: resp.StatusCode}
	}
	if resp.ContentLength > 0 && resp.ContentLength != meta.Size {
		return fmt.Errorf("size mismatch for %s: expected %d bytes, got %d", tarballURL, meta.Size, resp.ContentLength)
	}
	if err = os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(dest), ".download-")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer os.Remove(tmpName)
	hash := sha256.New()
	idle := time.AfterFunc(releaseIdleTimeout, func() {
		cancel(fmt.Errorf("no data for %s", releaseIdleTimeout))
	})
	defer idle.Stop()
	body := &idleReader{Reader: resp.Body, timer: idle, after: releaseIdleTimeout}
	written, copyErr := io.Copy(io.MultiWriter(f, hash), io.LimitReader(body, meta.Size+1))
	closeErr := f.Close()
	if cause := context.Cause(dctx); cause != nil {
		copyErr = cause // a cancelled transfer can also look like a normal end
	}
	if copyErr != nil {
		return fmt.Errorf("incomplete download of %s: %w", tarballURL, copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if written != meta.Size {
		return fmt.Errorf("size mismatch for %s: expected %d bytes, got %d", tarballURL, meta.Size, written)
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), meta.SHA256) {
		return fmt.Errorf("checksum mismatch for %s", tarballURL)
	}
	return os.Rename(tmpName, dest)
}

func (c *npmClient) installReleaseTarballRoot(ctx context.Context, plan *npmPlan, tmp, expectedName, repo string, meta releaseTarballManifest) (*npmNode, error) {
	file := filepath.Join(tmp, "release.tgz")
	if err := c.downloadReleaseTarball(ctx, repo, meta, file); err != nil {
		return nil, err
	}
	defer os.Remove(file)
	return c.extractTarballRoot(plan, tmp, file, expectedName, meta.Version, meta.File)
}

func (c *npmClient) extractTarballRoot(plan *npmPlan, tmp, file, expectedName, expectedVersion, label string) (*npmNode, error) {
	stage := filepath.Join(tmp, "release-pkg")
	if err := extractNPMTarball(file, stage); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(stage, "package.json"))
	if err != nil {
		return nil, fmt.Errorf("release tarball %s has no package.json: %w", label, err)
	}
	var v npmVersion
	if err = json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("invalid package.json in %s: %w", label, err)
	}
	if !packageName.MatchString(v.Name) || (expectedName != "" && v.Name != expectedName) {
		return nil, fmt.Errorf("release tarball package mismatch: expected %q, got %q", expectedName, v.Name)
	}
	if expectedVersion != "" && v.Version != expectedVersion {
		return nil, fmt.Errorf("release tarball version mismatch: manifest %s, package.json %s", expectedVersion, v.Version)
	}
	if !c.platformOK(&v) {
		return nil, fmt.Errorf("%s@%s does not support %s-%s", v.Name, v.Version, c.goos, c.goarch)
	}
	for _, hook := range []string{"preinstall", "install", "postinstall", "prepare"} {
		if v.Scripts[hook] != "" {
			fmt.Fprintf(c.log, "lminstall: %s@%s declares a %s script; lifecycle scripts are never executed\n", v.Name, v.Version, hook)
		}
	}
	dir := filepath.Join(plan.root, filepath.FromSlash(v.Name))
	if err = os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if err = os.Rename(stage, dir); err != nil {
		return nil, err
	}
	n := &npmNode{name: v.Name, ver: &v, dir: dir}
	plan.nodes[dir] = n
	return n, nil
}

// installLocalTarball installs a pre-verified local package tarball into prefix
// and resolves its dependencies from npm.
func (c *npmClient) installLocalTarball(ctx context.Context, prefix, file, expectedName, expectedVersion, goos string) (*npmNode, error) {
	nodeModules := filepath.Join(prefix, "lib", "node_modules")
	if goos == "windows" {
		nodeModules = filepath.Join(prefix, "node_modules")
	}
	if err := os.MkdirAll(nodeModules, 0o755); err != nil {
		return nil, err
	}
	plan := &npmPlan{root: nodeModules, nodes: map[string]*npmNode{}}
	tmp, err := os.MkdirTemp(prefix, "downloads-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	root, err := c.extractTarballRoot(plan, tmp, file, expectedName, expectedVersion, filepath.Base(file))
	if err != nil {
		return nil, err
	}
	plan.order = append(plan.order, root)
	plan.topLevel = root
	frontier := []*npmNode{root}
	for len(frontier) > 0 {
		var requests []npmRequest
		var names []string
		for _, n := range frontier {
			for _, r := range collectRequests(n) {
				requests = append(requests, r)
				real, _, err := parseDependencySpec(r.spec)
				if err == nil {
					if real == "" {
						real = r.name
					}
					names = append(names, real)
				}
			}
		}
		sort.Strings(names)
		var unique []string
		for i, n := range names {
			if (i == 0 || n != names[i-1]) && packageName.MatchString(n) {
				unique = append(unique, n)
			}
		}
		_ = c.fetchPackages(ctx, unique)
		frontier = nil
		for _, req := range requests {
			child, err := c.resolveRequest(ctx, plan, req, tmp)
			if err != nil {
				if req.optional || req.peer {
					fmt.Fprintf(c.log, "lminstall: skipping optional %s: %v\n", req.name, err)
					continue
				}
				return nil, fmt.Errorf("%s: %w", req.name, err)
			}
			if child != nil {
				frontier = append(frontier, child)
			}
		}
	}
	return root, nil
}

type npmVersion struct {
	Name                 string                             `json:"name"`
	Version              string                             `json:"version"`
	Dependencies         map[string]string                  `json:"dependencies"`
	OptionalDependencies map[string]string                  `json:"optionalDependencies"`
	PeerDependencies     map[string]string                  `json:"peerDependencies"`
	PeerDependenciesMeta map[string]struct{ Optional bool } `json:"peerDependenciesMeta"`
	Bin                  json.RawMessage                    `json:"bin"`
	OS                   stringList                         `json:"os"`
	CPU                  stringList                         `json:"cpu"`
	Libc                 stringList                         `json:"libc"`
	HasInstallScript     bool                               `json:"hasInstallScript"`
	Scripts              map[string]string                  `json:"scripts"`
	Dist                 struct {
		Tarball   string `json:"tarball"`
		Integrity string `json:"integrity"`
		Shasum    string `json:"shasum"`
	} `json:"dist"`
}

// stringList decodes npm's "string or array of strings" fields.
type stringList []string

func (s *stringList) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*s = stringList{one}
		return nil
	}
	var many []string
	if e := json.Unmarshal(b, &many); e != nil {
		return nil // malformed platform metadata is treated as unrestricted
	}
	*s = many
	return nil
}

type npmPackument struct {
	Name     string                 `json:"name"`
	DistTags map[string]string      `json:"dist-tags"`
	Versions map[string]*npmVersion `json:"versions"`
}

type npmClient struct {
	registry string
	goos     string // node naming: linux, darwin, win32
	goarch   string // node naming: x64, arm64
	libc     string // glibc or musl on Linux
	log      io.Writer
	mu       sync.Mutex
	cache    map[string]*npmPackument
}

func newNPMClient(m *Manager, log io.Writer) *npmClient {
	osName := map[string]string{"linux": "linux", "darwin": "darwin", "windows": "win32"}[m.OS]
	cpu := map[string]string{"amd64": "x64", "arm64": "arm64"}[m.Arch]
	libc := ""
	if m.OS == "linux" {
		libc = "glibc"
		if m.OS == runtime.GOOS && muslHost() {
			libc = "musl"
		}
	}
	registry := strings.TrimSuffix(os.Getenv("LMINSTALL_NPM_REGISTRY"), "/")
	if registry == "" {
		registry = defaultNPMRegistry
	}
	if log == nil {
		log = io.Discard
	}
	return &npmClient{registry: registry, goos: osName, goarch: cpu, libc: libc, log: log, cache: map[string]*npmPackument{}}
}

func matchesList(list stringList, value string) bool {
	if len(list) == 0 {
		return true
	}
	allowed := false
	hasPositive := false
	for _, item := range list {
		if strings.HasPrefix(item, "!") {
			if item[1:] == value {
				return false
			}
			continue
		}
		hasPositive = true
		if item == value {
			allowed = true
		}
	}
	return allowed || !hasPositive
}

func (c *npmClient) platformOK(v *npmVersion) bool {
	if !matchesList(v.OS, c.goos) || !matchesList(v.CPU, c.goarch) {
		return false
	}
	return c.libc == "" || matchesList(v.Libc, c.libc)
}

func (c *npmClient) packument(ctx context.Context, name string) (*npmPackument, error) {
	c.mu.Lock()
	if p, ok := c.cache[name]; ok {
		c.mu.Unlock()
		return p, nil
	}
	c.mu.Unlock()
	req, e := http.NewRequestWithContext(ctx, "GET", c.registry+"/"+strings.Replace(name, "/", "%2f", 1), nil)
	if e != nil {
		return nil, e
	}
	req.Header.Set("Accept", "application/vnd.npm.install-v1+json; q=1.0, application/json; q=0.8, */*")
	req.Header.Set("User-Agent", "lminstall")
	resp, e := secureDo(req)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("npm registry lookup for %s: %s", name, resp.Status)
	}
	var p npmPackument
	if e = json.NewDecoder(resp.Body).Decode(&p); e != nil {
		return nil, fmt.Errorf("npm registry metadata for %s: %w", name, e)
	}
	c.mu.Lock()
	c.cache[name] = &p
	c.mu.Unlock()
	return &p, nil
}

// resolve selects a version for an npm dependency specifier (range, exact
// version or dist-tag).
func (p *npmPackument) resolve(spec string) (*npmVersion, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		spec = "*"
	}
	if v, ok := p.DistTags[spec]; ok {
		if ver := p.Versions[v]; ver != nil {
			return ver, nil
		}
	}
	if ver := p.Versions[spec]; ver != nil {
		return ver, nil
	}
	rng, e := parseSemverRange(spec)
	if e != nil {
		return nil, fmt.Errorf("%s: %w", p.Name, e)
	}
	// npm prefers the latest dist-tag whenever it satisfies the range.
	if latest := p.DistTags["latest"]; latest != "" {
		if v, ok := parseSemver(latest); ok && rng.satisfies(v) && p.Versions[latest] != nil {
			return p.Versions[latest], nil
		}
	}
	names := make([]string, 0, len(p.Versions))
	for k := range p.Versions {
		names = append(names, k)
	}
	best, ok := maxSatisfying(names, rng)
	if !ok {
		return nil, fmt.Errorf("no version of %s satisfies %q", p.Name, spec)
	}
	return p.Versions[best], nil
}

// dependency specifiers: registry ranges and npm: aliases only.
func parseDependencySpec(spec string) (real, rng string, e error) {
	if strings.HasPrefix(spec, "npm:") {
		alias := strings.TrimPrefix(spec, "npm:")
		at := strings.LastIndex(alias, "@")
		if at <= 0 {
			return alias, "*", nil
		}
		return alias[:at], alias[at+1:], nil
	}
	for _, prefix := range []string{"file:", "git+", "git:", "github:", "http:", "https:", "link:", "workspace:"} {
		if strings.HasPrefix(spec, prefix) {
			return "", "", fmt.Errorf("unsupported dependency specifier %q", spec)
		}
	}
	if strings.Contains(spec, "/") && !strings.ContainsAny(spec, " <>=~^|") && !strings.HasPrefix(spec, ".") {
		return "", "", fmt.Errorf("unsupported dependency specifier %q", spec)
	}
	return "", spec, nil
}

type npmNode struct {
	name string // directory name under node_modules
	ver  *npmVersion
	dir  string // absolute package directory
}

type npmRequest struct {
	parent   *npmNode // nil for the root
	name     string   // dependency (alias) name
	spec     string
	optional bool
	peer     bool
}

type npmPlan struct {
	root     string // node_modules root
	nodes    map[string]*npmNode
	order    []*npmNode
	topLevel *npmNode
}

func (c *npmClient) satisfied(node *npmNode, real, rng string) bool {
	if real != "" && node.ver.Name != real {
		return false
	}
	if v, ok := parseSemver(node.ver.Version); ok {
		if r, e := parseSemverRange(rng); e == nil {
			return r.satisfies(v)
		}
	}
	return node.ver.Version == rng
}

// place decides where a dependency lives, following Node's upward lookup.
func (plan *npmPlan) place(c *npmClient, req npmRequest, real, rng string) (dir string, reuse *npmNode) {
	start := plan.root
	if req.parent != nil {
		start = filepath.Join(req.parent.dir, "node_modules")
	}
	for level := start; ; {
		if n, ok := plan.nodes[filepath.Join(level, filepath.FromSlash(req.name))]; ok {
			if c.satisfied(n, real, rng) {
				return "", n
			}
			return filepath.Join(start, filepath.FromSlash(req.name)), nil
		}
		if level == plan.root {
			break
		}
		// Step out of this package into the node_modules directory that holds it.
		up := filepath.Dir(filepath.Dir(level))
		if strings.HasPrefix(filepath.Base(up), "@") {
			up = filepath.Dir(up)
		}
		level = up
	}
	return filepath.Join(plan.root, filepath.FromSlash(req.name)), nil
}

// integrityDigest converts an npm integrity string (or legacy shasum) into the
// digest form understood by download().
func integrityDigest(v *npmVersion) (string, error) {
	var best string
	for _, token := range strings.Fields(v.Dist.Integrity) {
		algo, b64, ok := strings.Cut(token, "-")
		if !ok {
			continue
		}
		raw, e := base64.StdEncoding.DecodeString(b64)
		if e != nil {
			continue
		}
		switch algo {
		case "sha512":
			if len(raw) == 64 {
				return "sha512:" + hex.EncodeToString(raw), nil
			}
		case "sha256":
			if len(raw) == 32 {
				best = "sha256:" + hex.EncodeToString(raw)
			}
		}
	}
	if best != "" {
		return best, nil
	}
	if len(v.Dist.Shasum) == 40 {
		return "sha1:" + strings.ToLower(v.Dist.Shasum), nil
	}
	return "", fmt.Errorf("%s@%s: registry provides no usable integrity digest", v.Name, v.Version)
}

// extractNPMTarball unpacks an npm package tarball, removing its single
// top-level directory (conventionally "package/"). Links and devices are refused.
func extractNPMTarball(archive, dest string) error {
	if e := os.MkdirAll(dest, 0o755); e != nil {
		return e
	}
	root, e := os.OpenRoot(dest)
	if e != nil {
		return e
	}
	defer root.Close()
	f, e := os.Open(archive)
	if e != nil {
		return e
	}
	defer f.Close()
	gz, e := gzip.NewReader(f)
	if e != nil {
		return e
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	mkdir := func(rel string) error {
		part := ""
		for _, seg := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
			if seg == "." || seg == "" {
				continue
			}
			part = filepath.Join(part, seg)
			if err := root.Mkdir(part, 0o755); err != nil && !os.IsExist(err) {
				return err
			}
		}
		return nil
	}
	for {
		h, e := tr.Next()
		if e == io.EOF {
			_, e = io.Copy(io.Discard, gz)
			return e
		}
		if e != nil {
			return e
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.ReplaceAll(h.Name, "\\", "/")
		_, rest, found := strings.Cut(name, "/")
		if !found || rest == "" {
			continue // the top-level directory entry itself
		}
		if _, e = archivePath(dest, rest); e != nil {
			return e
		}
		rel := filepath.FromSlash(path.Clean(rest))
		switch h.Typeflag {
		case tar.TypeDir:
			if e = mkdir(rel); e != nil {
				return e
			}
		case tar.TypeReg, tar.TypeRegA:
			if e = mkdir(filepath.Dir(rel)); e != nil {
				return e
			}
			mode := os.FileMode(h.Mode).Perm() & 0o755
			mode |= 0o644
			out, e := root.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if e != nil {
				return e
			}
			_, ce := io.Copy(out, tr)
			cl := out.Close()
			if ce != nil {
				return ce
			}
			if cl != nil {
				return cl
			}
		default:
			// npm drops links and special files from registry tarballs.
			continue
		}
	}
}

var packageName = regexp.MustCompile(`^(?:@[a-z0-9][a-z0-9._~-]*/)?[a-z0-9][a-z0-9._~-]*$`)

func (c *npmClient) fetchPackages(ctx context.Context, names []string) error {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	errs := make([]error, len(names))
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			_, errs[i] = c.packument(ctx, name)
		}(i, name)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// installInto resolves and installs the requested root package (a registry
// spec such as name@latest, or a GitHub project URL) into a fresh prefix.
func (c *npmClient) installInto(ctx context.Context, prefix, spec, goos string) (*npmNode, error) {
	return c.installIntoWithRelease(ctx, prefix, spec, "", "", goos)
}

func (c *npmClient) installIntoWithRelease(ctx context.Context, prefix, spec, releaseRepo, installedPrefix, goos string) (*npmNode, error) {
	nodeModules := filepath.Join(prefix, "lib", "node_modules")
	if goos == "windows" {
		nodeModules = filepath.Join(prefix, "node_modules")
	}
	if e := os.MkdirAll(nodeModules, 0o755); e != nil {
		return nil, e
	}
	plan := &npmPlan{root: nodeModules, nodes: map[string]*npmNode{}}
	tmp, e := os.MkdirTemp(prefix, "downloads-")
	if e != nil {
		return nil, e
	}
	defer os.RemoveAll(tmp)

	// Root package.
	var root *npmNode
	if strings.HasPrefix(spec, "git+https://") || strings.HasPrefix(spec, "github:") {
		var err error
		root, err = c.installGitHubRoot(ctx, plan, tmp, spec)
		if err != nil {
			return nil, err
		}
	} else {
		name, rng := spec, "latest"
		if at := strings.LastIndex(spec, "@"); at > 0 {
			name, rng = spec[:at], spec[at+1:]
		}
		if !packageName.MatchString(name) {
			return nil, fmt.Errorf("invalid npm package name %q", name)
		}
		installed := ""
		if installedPrefix != "" {
			installed = installedNPMVersion(installedPrefix, goos, name)
		}
		if releaseRepo != "" && (rng == "latest" || rng == "") {
			meta, fallback, err := c.fetchReleaseTarballManifest(ctx, releaseRepo)
			if err == nil {
				if err = refuseOlder(meta.Version, installed); err != nil {
					return nil, err
				}
				root, err = c.installReleaseTarballRoot(ctx, plan, tmp, name, releaseRepo, meta)
				if err != nil {
					return nil, err
				}
			} else if fallback {
				fmt.Fprintf(c.log, "lminstall: GitHub release %s unavailable (%v); falling back to npm\n", releaseRepo, err)
			} else {
				return nil, err
			}
		}
		if root == nil {
			pk, err := c.packument(ctx, name)
			if err != nil {
				return nil, err
			}
			ver, err := pk.resolve(rng)
			if err != nil {
				return nil, err
			}
			if err = refuseOlder(ver.Version, installed); err != nil {
				return nil, err
			}
			if !c.platformOK(ver) {
				return nil, fmt.Errorf("%s@%s does not support %s-%s", name, ver.Version, c.goos, c.goarch)
			}
			root = &npmNode{name: name, ver: ver, dir: filepath.Join(nodeModules, filepath.FromSlash(name))}
			if err = c.materialize(ctx, root, tmp); err != nil {
				return nil, err
			}
			plan.nodes[root.dir] = root
		}
	}
	plan.order = append(plan.order, root)
	plan.topLevel = root

	frontier := []*npmNode{root}
	for len(frontier) > 0 {
		var requests []npmRequest
		var names []string
		for _, n := range frontier {
			for _, r := range collectRequests(n) {
				requests = append(requests, r)
				real, _, err := parseDependencySpec(r.spec)
				if err == nil {
					if real == "" {
						real = r.name
					}
					names = append(names, real)
				}
			}
		}
		sort.Strings(names)
		var unique []string
		for i, n := range names {
			if (i == 0 || n != names[i-1]) && packageName.MatchString(n) {
				unique = append(unique, n)
			}
		}
		// Optional/peer failures are tolerated individually below.
		_ = c.fetchPackages(ctx, unique)
		frontier = nil
		for _, req := range requests {
			child, err := c.resolveRequest(ctx, plan, req, tmp)
			if err != nil {
				if req.optional || req.peer {
					fmt.Fprintf(c.log, "lminstall: skipping optional %s: %v\n", req.name, err)
					continue
				}
				return nil, fmt.Errorf("%s: %w", req.name, err)
			}
			if child != nil {
				frontier = append(frontier, child)
			}
		}
	}
	return root, nil
}

func collectRequests(n *npmNode) []npmRequest {
	var out []npmRequest
	keys := func(m map[string]string) []string {
		var k []string
		for key := range m {
			k = append(k, key)
		}
		sort.Strings(k)
		return k
	}
	for _, k := range keys(n.ver.Dependencies) {
		if _, dup := n.ver.OptionalDependencies[k]; dup {
			continue
		}
		out = append(out, npmRequest{parent: n, name: k, spec: n.ver.Dependencies[k]})
	}
	for _, k := range keys(n.ver.OptionalDependencies) {
		out = append(out, npmRequest{parent: n, name: k, spec: n.ver.OptionalDependencies[k], optional: true})
	}
	for _, k := range keys(n.ver.PeerDependencies) {
		if _, ok := n.ver.Dependencies[k]; ok {
			continue
		}
		if meta, ok := n.ver.PeerDependenciesMeta[k]; ok && meta.Optional {
			continue
		}
		out = append(out, npmRequest{parent: n, name: k, spec: n.ver.PeerDependencies[k], peer: true})
	}
	return out
}

// resolveRequest installs one dependency. It returns the new node (whose own
// dependencies must be processed) or nil when an installed copy is reused.
func (c *npmClient) resolveRequest(ctx context.Context, plan *npmPlan, req npmRequest, tmp string) (*npmNode, error) {
	real, rng, e := parseDependencySpec(req.spec)
	if e != nil {
		return nil, e
	}
	if real == "" {
		real = req.name
	}
	if !packageName.MatchString(real) || !packageName.MatchString(req.name) {
		return nil, fmt.Errorf("invalid dependency name %q", req.name)
	}
	alias := ""
	if real != req.name {
		alias = real
	}
	dir, reuse := plan.place(c, req, alias, rng)
	if reuse != nil {
		return nil, nil
	}
	pk, e := c.packument(ctx, real)
	if e != nil {
		return nil, e
	}
	ver, e := pk.resolve(rng)
	if e != nil {
		return nil, e
	}
	if !c.platformOK(ver) {
		if req.optional {
			return nil, nil // normal npm behaviour: silently skipped
		}
		return nil, fmt.Errorf("%s@%s does not support %s-%s", real, ver.Version, c.goos, c.goarch)
	}
	node := &npmNode{name: req.name, ver: ver, dir: dir}
	if e = c.materialize(ctx, node, tmp); e != nil {
		if req.optional {
			return nil, e
		}
		return nil, e
	}
	plan.nodes[dir] = node
	plan.order = append(plan.order, node)
	return node, nil
}

func (c *npmClient) materialize(ctx context.Context, n *npmNode, tmp string) error {
	digest, e := integrityDigest(n.ver)
	if e != nil {
		return e
	}
	loc := n.ver.Dist.Tarball
	if u, err := url.Parse(loc); err != nil || u.Scheme != "https" {
		return fmt.Errorf("%s@%s: tarball URL must be HTTPS: %q", n.ver.Name, n.ver.Version, loc)
	}
	file := filepath.Join(tmp, strings.NewReplacer("/", "_", "@", "").Replace(n.ver.Name)+"-"+n.ver.Version+".tgz")
	if e = download(ctx, loc, file, digest); e != nil {
		return fmt.Errorf("%s@%s: %w", n.ver.Name, n.ver.Version, e)
	}
	defer os.Remove(file)
	if n.ver.HasInstallScript {
		fmt.Fprintf(c.log, "lminstall: %s@%s declares install scripts; lifecycle scripts are never executed\n", n.ver.Name, n.ver.Version)
	}
	return extractNPMTarball(file, n.dir)
}

var githubProject = regexp.MustCompile(`^(?:git\+https://github\.com/|github:)([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?(?:#([A-Za-z0-9_./-]+))?$`)

// installGitHubRoot installs a GitHub project the way npm does for a git spec,
// from GitHub's source tarball for the default branch (or #ref).
func (c *npmClient) installGitHubRoot(ctx context.Context, plan *npmPlan, tmp, spec string) (*npmNode, error) {
	m := githubProject.FindStringSubmatch(spec)
	if m == nil {
		return nil, fmt.Errorf("unsupported git npm specifier %q (only github.com projects are supported)", spec)
	}
	ref := m[3]
	if ref == "" {
		ref = "HEAD"
	}
	file := filepath.Join(tmp, "project.tgz")
	if e := download(ctx, "https://codeload.github.com/"+m[1]+"/"+m[2]+"/tar.gz/"+ref, file, ""); e != nil {
		return nil, e
	}
	stage := filepath.Join(tmp, "project")
	if e := extractNPMTarball(file, stage); e != nil {
		return nil, e
	}
	b, e := os.ReadFile(filepath.Join(stage, "package.json"))
	if e != nil {
		return nil, fmt.Errorf("GitHub project %s/%s has no package.json: %w", m[1], m[2], e)
	}
	var v npmVersion
	if e = json.Unmarshal(b, &v); e != nil {
		return nil, e
	}
	if !packageName.MatchString(v.Name) {
		return nil, fmt.Errorf("invalid package name %q in %s/%s", v.Name, m[1], m[2])
	}
	for _, hook := range []string{"preinstall", "install", "postinstall", "prepare"} {
		if v.Scripts[hook] != "" {
			fmt.Fprintf(c.log, "lminstall: %s declares a %s script; lifecycle scripts are never executed\n", v.Name, hook)
		}
	}
	dir := filepath.Join(plan.root, filepath.FromSlash(v.Name))
	if e = os.MkdirAll(filepath.Dir(dir), 0o755); e != nil {
		return nil, e
	}
	if e = os.Rename(stage, dir); e != nil {
		return nil, e
	}
	n := &npmNode{name: v.Name, ver: &v, dir: dir}
	plan.nodes[dir] = n
	return n, nil
}

// binEntries returns bin name -> relative script path for a package.
func binEntries(v *npmVersion) (map[string]string, error) {
	if len(v.Bin) == 0 || string(v.Bin) == "null" {
		return nil, nil
	}
	var one string
	if json.Unmarshal(v.Bin, &one) == nil {
		name := v.Name
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		return map[string]string{name: one}, nil
	}
	var many map[string]string
	if e := json.Unmarshal(v.Bin, &many); e != nil {
		return nil, fmt.Errorf("invalid bin field in %s: %w", v.Name, e)
	}
	return many, nil
}

// linkBins publishes the root package's executables the way a global npm
// install does: <prefix>/bin symlinks on POSIX, and both .cmd and POSIX sh
// shims in the prefix on Windows (so cmd/PowerShell and Git Bash both work).
func linkBins(prefix, goos string, root *npmNode) error {
	bins, e := binEntries(root.ver)
	if e != nil {
		return e
	}
	for name, entry := range bins {
		if name == "" || strings.ContainsAny(name, `/\:`) || name == ".." || name == "." {
			return fmt.Errorf("unsafe bin name %q", name)
		}
		target, e := relative(root.dir, entry)
		if e != nil {
			return e
		}
		if info, e := os.Stat(target); e != nil || info.IsDir() {
			return fmt.Errorf("%s: declared bin %s is missing", root.ver.Name, entry)
		}
		if goos == "windows" {
			rel, e := filepath.Rel(prefix, target)
			if e != nil {
				return e
			}
			isExe := strings.EqualFold(filepath.Ext(target), ".exe")
			cmdText, e := npmCmdShim(rel, isExe)
			if e != nil {
				return e
			}
			posixText, e := npmPosixShim(rel, isExe)
			if e != nil {
				return e
			}
			if e = os.WriteFile(filepath.Join(prefix, name+".cmd"), []byte(cmdText), 0o644); e != nil {
				return e
			}
			if e = os.WriteFile(filepath.Join(prefix, name), []byte(posixText), 0o755); e != nil {
				return e
			}
			if e = verifyNPMShim(prefix, name); e != nil {
				return e
			}
			continue
		}
		if e = os.Chmod(target, 0o755); e != nil {
			return e
		}
		if e = os.MkdirAll(filepath.Join(prefix, "bin"), 0o755); e != nil {
			return e
		}
		rel, e := filepath.Rel(filepath.Join(prefix, "bin"), target)
		if e != nil {
			return e
		}
		link := filepath.Join(prefix, "bin", name)
		os.Remove(link)
		if e = os.Symlink(rel, link); e != nil {
			return e
		}
		if info, e := os.Stat(link); e != nil || info.IsDir() {
			return fmt.Errorf("%s: published bin link %s target is missing", root.ver.Name, link)
		}
	}
	return nil
}

func npmCmdShim(rel string, isExe bool) (string, error) {
	relWin := strings.ReplaceAll(filepath.ToSlash(rel), "/", "\\")
	if relWin == "" || strings.HasPrefix(relWin, "\\") || strings.ContainsAny(relWin, "\r\n\"%") {
		return "", fmt.Errorf("package path cannot be represented by a Windows shim: %q", rel)
	}
	if isExe {
		return "@ECHO off\r\n\"%~dp0\\" + relWin + "\" %*\r\n", nil
	}
	return "@ECHO off\r\nSETLOCAL\r\nSET \"_prog=node\"\r\nIF EXIST \"%~dp0\\node.exe\" SET \"_prog=%~dp0\\node.exe\"\r\n\"%_prog%\" \"%~dp0\\" + relWin + "\" %*\r\n", nil
}

func npmPosixShim(rel string, isExe bool) (string, error) {
	relSlash := filepath.ToSlash(rel)
	if relSlash == "" || strings.HasPrefix(relSlash, "/") || strings.ContainsAny(relSlash, "\r\n\"'$`\\") {
		return "", fmt.Errorf("package path cannot be represented by a POSIX shim: %q", rel)
	}
	header := "#!/bin/sh\n" +
		"self=$0\n" +
		"case \"$(uname -s 2>/dev/null)\" in\n" +
		"  CYGWIN*|MINGW*|MSYS*)\n" +
		"    if command -v cygpath >/dev/null 2>&1; then\n" +
		"      self=$(cygpath -m \"$self\")\n" +
		"    fi\n" +
		"    ;;\n" +
		"esac\n" +
		"basedir=$(dirname \"$self\")\n"
	if isExe {
		return header + "exec \"$basedir/" + relSlash + "\" \"$@\"\n", nil
	}
	return header +
		"if [ -x \"$basedir/node.exe\" ]; then\n" +
		"  exec \"$basedir/node.exe\" \"$basedir/" + relSlash + "\" \"$@\"\n" +
		"elif [ -x \"$basedir/node\" ]; then\n" +
		"  exec \"$basedir/node\" \"$basedir/" + relSlash + "\" \"$@\"\n" +
		"else\n" +
		"  exec node \"$basedir/" + relSlash + "\" \"$@\"\n" +
		"fi\n", nil
}

var npmPosixShimTarget = regexp.MustCompile(`(?m)^[ \t]*exec (?:node )?"\$basedir/([^"\r\n]+)" "\$@"$`)

// verifyNPMShim checks that both Windows .cmd and POSIX sh shims exist, match
// the expected templates, and point at an existing target inside prefix.
func verifyNPMShim(prefix, name string) error {
	cmdPath := filepath.Join(prefix, name+".cmd")
	cmdInfo, e := os.Stat(cmdPath)
	if e != nil || cmdInfo.IsDir() {
		return fmt.Errorf("missing npm Windows shim %s; run install to repair", cmdPath)
	}
	posixPath := filepath.Join(prefix, name)
	posixInfo, e := os.Stat(posixPath)
	if e != nil || posixInfo.IsDir() {
		return fmt.Errorf("missing npm POSIX shim %s; run install to repair", posixPath)
	}
	posixBody, e := os.ReadFile(posixPath)
	if e != nil {
		return fmt.Errorf("unreadable npm POSIX shim %s: %w", posixPath, e)
	}
	match := npmPosixShimTarget.FindSubmatch(posixBody)
	if match == nil {
		return fmt.Errorf("invalid npm POSIX shim %s; run install to repair", posixPath)
	}
	rel := string(match[1])
	target, e := relative(prefix, rel)
	if e != nil {
		return fmt.Errorf("invalid npm POSIX shim target in %s: %w", posixPath, e)
	}
	targetInfo, e := os.Stat(target)
	if e != nil || targetInfo.IsDir() {
		return fmt.Errorf("npm POSIX shim %s target %s is missing; run install to repair", posixPath, target)
	}
	isExe := strings.EqualFold(filepath.Ext(target), ".exe")
	wantPosix, e := npmPosixShim(rel, isExe)
	if e != nil || string(posixBody) != wantPosix {
		return fmt.Errorf("changed npm POSIX shim %s; run install to repair", posixPath)
	}
	cmdBody, e := os.ReadFile(cmdPath)
	if e != nil {
		return fmt.Errorf("unreadable npm Windows shim %s: %w", cmdPath, e)
	}
	wantCmd, e := npmCmdShim(rel, isExe)
	if e != nil || string(cmdBody) != wantCmd {
		return fmt.Errorf("changed npm Windows shim %s; run install to repair", cmdPath)
	}
	return nil
}

func (m *Manager) checkNPMLauncher(p Provider, bin string) error {
	binPath, e := relative(m.dir(p.ID), bin)
	if e != nil {
		return e
	}
	base := filepath.Base(binPath)
	name := p.Binary
	if ext := filepath.Ext(base); strings.EqualFold(ext, ".cmd") {
		name = base[:len(base)-len(ext)]
	}
	return verifyNPMShim(filepath.Dir(binPath), name)
}

// npm installs a registry or GitHub package into <provider>/npm with no external
// tools, verifies the published command, then atomically swaps it into place.
func (m *Manager) npm(ctx context.Context, p Provider, r Recipe, dir string) (string, string, string, error) {
	stage, e := os.MkdirTemp(dir, "npm-stage-")
	if e != nil {
		return "", "", "", e
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(stage)
		}
	}()
	client := newNPMClient(m, m.Log)
	// Only a release-backed package has two sources that can disagree on "latest".
	current := ""
	if r.Repository != "" {
		current = filepath.Join(dir, "npm")
	}
	root, e := client.installIntoWithRelease(ctx, stage, r.Package, r.Repository, current, m.OS)
	var older *olderVersionError
	if errors.As(e, &older) {
		bin := filepath.ToSlash(m.expand(r.Bin, dir))
		if version, err := m.verify(ctx, p, r, bin); err == nil {
			fmt.Fprintf(m.Log, "lminstall: %v; keeping it\n", older)
			return bin, m.expand(r.BinDir, dir), version, nil
		}
		// The newer installation does not run: an older one that does is a repair.
		root, e = client.installIntoWithRelease(ctx, stage, r.Package, r.Repository, "", m.OS)
	}
	if e != nil {
		return "", "", "", e
	}
	if e = linkBins(stage, m.OS, root); e != nil {
		return "", "", "", e
	}
	bin := m.expand(r.Bin, dir)
	binRel := filepath.ToSlash(bin)
	if !strings.HasPrefix(binRel, "npm/") {
		return "", "", "", fmt.Errorf("npm recipe binary must be below npm/: %s", bin)
	}
	staged := filepath.ToSlash(filepath.Join(filepath.Base(stage), strings.TrimPrefix(binRel, "npm/")))
	if m.OS == "windows" {
		if e = m.checkNPMLauncher(p, staged); e != nil {
			return "", "", "", e
		}
	}
	version, e := m.verify(ctx, p, r, staged)
	if e != nil {
		return "", "", "", e
	}
	final := filepath.Join(dir, "npm")
	if e = os.RemoveAll(final); e != nil {
		return "", "", "", e
	}
	if e = os.Rename(stage, final); e != nil {
		return "", "", "", e
	}
	keep = true
	if m.OS == "windows" {
		if e = m.checkNPMLauncher(p, bin); e != nil {
			return "", "", "", e
		}
	}
	return bin, m.expand(r.BinDir, dir), version, nil
}
