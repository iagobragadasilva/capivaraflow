// Package update finds new capivaraflow releases on GitHub and installs them.
//
// Releases carry one binary per platform, named capi_<os>_<arch> (with
// ".exe" on Windows), and a SHA256SUMS file. Installing a release downloads
// the binary for this platform, checks its sum, checks that it runs, and
// replaces the current binary atomically. The binary it replaces is kept: when
// the new one does not come up after the restart, the updater puts the old one
// back and records why (guard.go).
//
// The service runs as an unprivileged user that cannot replace its own
// binary, so the web app only asks for an update: it writes the version to a
// request file, and a root systemd unit (installed by capi local install) runs
// "capi local recover --request FILE" to apply it. That command only accepts a
// release newer than the installed one.
package update

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultRepository is where official releases are published.
const DefaultRepository = "iagobragadasilva/capivaraflow"

var versionRE = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(-[0-9A-Za-z.-]+)?$`)

// Valid reports whether v is a release version such as v1.2.3 or v1.2.3-rc.1.
func Valid(v string) bool { return versionRE.MatchString(strings.TrimSpace(v)) }

// Compare orders two release versions: -1, 0 or 1. A pre-release sorts before
// its release. A build made some commits after a release (v1.2.3-4-gabc1234,
// as git describes it) sorts after that release and before the next one, so a
// server running one is not offered the release it already contains. Versions
// that are not releases at all sort first.
func Compare(a, b string) int {
	pa, oka := parse(a)
	pb, okb := parse(b)
	switch {
	case !oka && !okb:
		return 0
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := 0; i < 3; i++ {
		if pa.n[i] != pb.n[i] {
			if pa.n[i] < pb.n[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa.pre == pb.pre:
		switch {
		case pa.after < pb.after:
			return -1
		case pa.after > pb.after:
			return 1
		}
		return 0
	case pa.pre == "":
		return 1
	case pb.pre == "":
		return -1
	case pa.pre < pb.pre:
		return -1
	}
	return 1
}

type semver struct {
	n     [3]int
	pre   string
	after int // commits since the release, in a build made between releases
}

// afterRE is the tail git describe adds to a build made after a tag.
var afterRE = regexp.MustCompile(`(?:^|-)(\d+)-g[0-9a-f]{4,40}(?:-dirty)?$`)

func parse(v string) (semver, bool) {
	m := versionRE.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return semver{}, false
	}
	var s semver
	for i := 0; i < 3; i++ {
		s.n[i], _ = strconv.Atoi(m[i+1])
	}
	s.pre = strings.TrimSuffix(strings.TrimPrefix(m[4], "-"), "-dirty")
	if t := afterRE.FindStringSubmatch(s.pre); t != nil {
		s.after, _ = strconv.Atoi(t[1])
		s.pre = strings.TrimSuffix(s.pre, t[0])
	}
	return s, true
}

// Release is a published version.
type Release struct {
	Version     string    `json:"version"`
	Name        string    `json:"name"`
	Notes       string    `json:"notes"`
	URL         string    `json:"url"`
	PublishedAt time.Time `json:"publishedAt"`
}

// AssetName is the binary of a release for a platform.
func AssetName(goos, goarch string) string {
	n := "capi_" + goos + "_" + goarch
	if goos == "windows" {
		n += ".exe"
	}
	return n
}

// Client talks to GitHub releases.
type Client struct {
	Repository string
	HTTP       *http.Client
	// API and Download default to GitHub; tests point them elsewhere.
	API, Download string
	// Progress, when set, is told each step of Install as it starts, and
	// how far the download is.
	Progress func(Step)
}

// The steps of Install, in order.
const (
	StepChecksums = "checksums" // reading the release's SHA256SUMS
	StepDownload  = "download"  // Done of Total bytes (Total 0: unknown), many times
	StepVerify    = "verify"    // comparing the SHA-256
	StepTry       = "try"       // running the downloaded binary
	StepReplace   = "replace"   // keeping the old binary and putting the new one in place
)

// Step is one piece of news from Install.
type Step struct {
	Name        string
	File        string // download: the release file
	Done, Total int64  // download
}

func (c *Client) say(s Step) {
	if c.Progress != nil {
		c.Progress(s)
	}
}

// counter reports the bytes that pass through it.
type counter struct {
	c     *Client
	file  string
	done  int64
	total int64
}

func (p *counter) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	p.c.say(Step{Name: StepDownload, File: p.file, Done: p.done, Total: p.total})
	return len(b), nil
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (c *Client) repo() string {
	if c.Repository != "" {
		return c.Repository
	}
	return DefaultRepository
}

// Latest returns the newest published release (pre-releases excluded).
func (c *Client) Latest(ctx context.Context) (Release, error) {
	api := c.API
	if api == "" {
		api = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/repos/"+c.repo()+"/releases/latest", nil)
	if err != nil {
		return Release{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "capivaraflow-update")
	resp, err := c.http().Do(req)
	if err != nil {
		return Release{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Release{}, errors.New("no published release found")
	}
	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("release lookup: %s", resp.Status)
	}
	var r struct {
		Tag         string    `json:"tag_name"`
		Name        string    `json:"name"`
		Body        string    `json:"body"`
		URL         string    `json:"html_url"`
		PublishedAt time.Time `json:"published_at"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&r); err != nil {
		return Release{}, err
	}
	if !Valid(r.Tag) {
		return Release{}, fmt.Errorf("latest release has an unexpected tag %q", r.Tag)
	}
	return Release{Version: r.Tag, Name: r.Name, Notes: r.Body, URL: r.URL, PublishedAt: r.PublishedAt}, nil
}

func (c *Client) downloadURL(version, file string) string {
	base := c.Download
	if base == "" {
		base = "https://github.com"
	}
	return base + "/" + c.repo() + "/releases/download/" + version + "/" + file
}

func (c *Client) get(ctx context.Context, url string, w io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "capivaraflow-update")
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	if c.Progress != nil && limit > 1<<20 {
		file := url[strings.LastIndex(url, "/")+1:]
		c.say(Step{Name: StepDownload, File: file, Total: max(resp.ContentLength, 0)})
		w = io.MultiWriter(w, &counter{c: c, file: file, total: max(resp.ContentLength, 0)})
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err == nil && n > limit {
		err = fmt.Errorf("download %s: larger than expected", url)
	}
	return err
}

// Install downloads version for this platform, checks it against the
// release's SHA256SUMS and that it runs, and atomically replaces target.
func (c *Client) Install(ctx context.Context, version, target string) error {
	if !Valid(version) {
		return fmt.Errorf("%q is not a release version", version)
	}
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	var sums strings.Builder
	c.say(Step{Name: StepChecksums})
	if err := c.get(ctx, c.downloadURL(version, "SHA256SUMS"), &sums, 1<<20); err != nil {
		return err
	}
	want := ""
	sc := bufio.NewScanner(strings.NewReader(sums.String()))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == asset {
			want = strings.ToLower(f[0])
		}
	}
	if len(want) != 64 {
		return fmt.Errorf("release %s has no %s", version, asset)
	}
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".capivaraflow-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if err := c.get(ctx, c.downloadURL(version, asset), io.MultiWriter(tmp, h), 1<<30); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	c.say(Step{Name: StepVerify})
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s: checksum mismatch (got %s, want %s)", asset, got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	c.say(Step{Name: StepTry})
	out, err := exec.CommandContext(ctx, tmp.Name(), "version").Output()
	if err != nil {
		return fmt.Errorf("the downloaded binary does not run: %w", err)
	}
	if !strings.Contains(string(out), strings.TrimPrefix(version, "v")) {
		return fmt.Errorf("the downloaded binary reports %q, not %s", strings.TrimSpace(string(out)), version)
	}
	c.say(Step{Name: StepReplace})
	// keep what is being replaced, so a release that does not come up can be undone
	if err := keepPrevious(target); err != nil {
		return fmt.Errorf("keep the installed binary: %w", err)
	}
	return os.Rename(tmp.Name(), target)
}

// Checker caches the latest release for the web app.
type Checker struct {
	Client  *Client
	Current string
	// RequestFile, when set, is where the app asks the root updater for a
	// version (see the package comment).
	RequestFile string
	Every       time.Duration

	mu      sync.Mutex
	latest  *Release
	checked time.Time
	err     error
}

// Status is what the app shows about updates.
type Status struct {
	Current   string     `json:"current"`
	Latest    *Release   `json:"latest,omitempty"`
	Available bool       `json:"available"`
	CanApply  bool       `json:"canApply"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
	Error     string     `json:"error,omitempty"`
	Pending   string     `json:"pending,omitempty"` // version asked for, not yet installed
	Last      *Result    `json:"last,omitempty"`    // how the last update ended
}

// Status returns the cached state, checking again when it is older than Every
// or when force is set.
func (k *Checker) Status(ctx context.Context, force bool) Status {
	k.mu.Lock()
	stale := force || k.checked.IsZero() || time.Since(k.checked) > k.every()
	k.mu.Unlock()
	if stale {
		k.Refresh(ctx)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s := Status{Current: k.Current, Latest: k.latest, CanApply: k.RequestFile != ""}
	if !k.checked.IsZero() {
		t := k.checked
		s.CheckedAt = &t
	}
	if k.err != nil {
		s.Error = k.err.Error()
	}
	if k.latest != nil {
		s.Available = Valid(k.Current) && Compare(k.latest.Version, k.Current) > 0
	}
	if k.RequestFile != "" {
		if b, err := os.ReadFile(k.RequestFile); err == nil {
			s.Pending = strings.TrimSpace(string(b))
		}
		s.Last = readResult(k.RequestFile)
	}
	return s
}

func (k *Checker) every() time.Duration {
	if k.Every > 0 {
		return k.Every
	}
	return 12 * time.Hour
}

// Refresh looks up the latest release now.
func (k *Checker) Refresh(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r, err := k.Client.Latest(ctx)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.checked = time.Now()
	k.err = err
	if err == nil {
		k.latest = &r
	}
}

// CanRequest says whether version could be asked for: this install updates
// itself and the version is newer than the one running.
func (k *Checker) CanRequest(version string) error {
	if k.RequestFile == "" {
		return errors.New("this installation cannot update itself; install the new release with deploy/install.sh")
	}
	if !Valid(version) || !Valid(k.Current) || Compare(version, k.Current) <= 0 {
		return fmt.Errorf("%s is not newer than the installed %s", version, k.Current)
	}
	return nil
}

// Request asks the root updater to install version.
func (k *Checker) Request(version string) error {
	if err := k.CanRequest(version); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(k.RequestFile), 0o750); err != nil {
		return err
	}
	tmp := k.RequestFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(version+"\n"), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, k.RequestFile)
}

// ApplyRequest is run by the root updater: it reads the requested version,
// removes the request, and installs it over target when it is newer than
// current. It returns the version installed, or "" when there was nothing to do.
func ApplyRequest(ctx context.Context, c *Client, requestFile, current, target string) (string, error) {
	// The request lives in a directory the service user owns, and this runs as
	// root: accept only a small regular file, and never echo its content.
	st, err := os.Lstat(requestFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer os.Remove(requestFile)
	if !st.Mode().IsRegular() || st.Size() > 128 {
		return "", errors.New("ignored an update request that is not a small regular file")
	}
	f, err := os.OpenFile(requestFile, os.O_RDONLY|syscallNoFollow, 0)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(f, 128))
	f.Close()
	if err != nil {
		return "", err
	}
	version := strings.TrimSpace(string(b))
	if !Valid(version) {
		return "", errors.New("ignored an update request that is not a release version")
	}
	if !Valid(current) || Compare(version, current) <= 0 {
		return "", fmt.Errorf("ignored a request for %s: not newer than the installed %s", version, current)
	}
	return version, c.Install(ctx, version, target)
}
