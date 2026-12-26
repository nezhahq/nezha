// Package agentrelease finds and downloads agent releases on behalf of agents
// that cannot reach a release server themselves.
package agentrelease

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"
	"golang.org/x/sync/singleflight"

	"github.com/nezhahq/nezha/pkg/frontend"
)

const (
	upstreamRepo = "nezhahq/agent"
	// The mirror carries the upstream releases under the same tags and file names.
	mirrorRepo     = "naiba/nezha-agent"
	upstreamMirror = "https://atomgit.com/" + mirrorRepo

	checksumsName = "checksums.txt"
	maxChecksums  = 1 << 20

	// Archives are kept in memory while they are being delivered. An agent
	// names its own platform and repository, so both limits are needed to
	// bound what a tenant's agents can make the dashboard hold.
	maxArchiveSize   = 32 << 20
	maxArchiveMemory = 64 << 20

	releaseTimeout  = 20 * time.Second
	downloadTimeout = 5 * time.Minute

	releaseTTL        = 5 * time.Minute
	failureTTL        = 15 * time.Second
	idleArchiveTTL    = 2 * time.Minute
	maxCachedReleases = 64
)

var githubRepo = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)

// Package is one downloadable agent archive whose contents are known in advance.
type Package struct {
	Version string // without a leading v
	Name    string
	Size    int64
	SHA256  string
	// urls lists places that serve the same file, in order of preference.
	urls []string
}

// NewerThan reports whether installing the package upgrades an agent that runs version.
func (p *Package) NewerThan(version string) bool {
	return semver.Compare("v"+p.Version, "v"+strings.TrimPrefix(version, "v")) > 0
}

type releaseServer interface {
	LatestRelease(ctx context.Context, repository string) (frontend.Release, error)
	Open(ctx context.Context, address string) (*http.Response, error)
}

// release maps archive names to the packages of one release.
type release struct {
	version         string
	packages        map[string]*Package
	missingChecksum map[string]bool
}

type cachedRelease struct {
	release *release
	err     error
	expires time.Time
}

// archive is a downloaded package, or one being downloaded. Its fields are
// guarded by Store.mu, except that data and err are final once loaded is closed.
type archive struct {
	loaded   chan struct{}
	data     []byte
	err      error
	cancel   context.CancelFunc
	users    int
	reserved int64
	idle     *time.Timer
}

// Store shares release lookups and downloads between agents, so updating many
// agents at once fetches each file once.
type Store struct {
	server  releaseServer
	lookups singleflight.Group

	mu       sync.Mutex
	releases map[string]cachedRelease
	archives map[string]*archive
	reserved int64
	// memoryFreed is closed and replaced whenever a waiting download may fit.
	memoryFreed chan struct{}
}

func NewStore() *Store { return newStore(frontend.NewClient()) }

func newStore(server releaseServer) *Store {
	return &Store{
		server:      server,
		releases:    make(map[string]cachedRelease),
		archives:    make(map[string]*archive),
		memoryFreed: make(chan struct{}),
	}
}

// ResolveRepository limits agent requests to the official sources and
// additional GitHub repositories explicitly enabled by the operator.
func ResolveRepository(source, repo string, allowed []string) (string, error) {
	switch source {
	case "", "github": // Older agents only reported their GitHub repository.
		if repo == "" || repo == upstreamRepo {
			return upstreamRepo, nil
		}
		if githubRepo.MatchString(repo) && slices.Contains(allowed, repo) {
			return repo, nil
		}
	case "atomgit":
		if repo == "" || repo == mirrorRepo {
			return upstreamMirror, nil
		}
	}
	return "", errors.New("agent release source or repository is not allowed")
}

// Latest returns the newest build for a platform from a resolved repository.
func (s *Store) Latest(ctx context.Context, repo, goos, goarch string) (*Package, error) {
	if repo == "" {
		repo = upstreamRepo
	}
	if repo != upstreamMirror && !githubRepo.MatchString(repo) {
		return nil, errors.New("invalid agent release repository")
	}
	latest, err := s.latestRelease(ctx, repo)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("nezha-agent_%s_%s.zip", goos, goarch)
	pkg := latest.packages[name]
	if pkg == nil && repo == upstreamRepo && latest.missingChecksum[name] {
		// A mirror can lag behind GitHub. Only accept its independently
		// verifiable archive for this exact release and platform.
		mirror, err := s.latestRelease(ctx, upstreamMirror)
		if err != nil {
			return nil, err
		}
		if mirror.version == latest.version {
			pkg = mirror.packages[name]
		}
	}
	if pkg == nil {
		return nil, fmt.Errorf("release %s of %s has no verifiable build for %q/%q", latest.version, repo, goos, goarch)
	}
	return pkg, nil
}

func (s *Store) latestRelease(ctx context.Context, repo string) (*release, error) {
	s.mu.Lock()
	cached, ok := s.releases[repo]
	s.mu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return cached.release, cached.err
	}
	// Other agents may be waiting for the same lookup, so it must not end with
	// the one that started it.
	lookup := s.lookups.DoChan(repo, func() (any, error) {
		found, err := s.findLatestRelease(context.WithoutCancel(ctx), repo)
		s.rememberRelease(repo, found, err)
		return found, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-lookup:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(*release), nil
	}
}

func (s *Store) rememberRelease(repo string, found *release, err error) {
	ttl := releaseTTL
	if err != nil {
		// Long enough for the rest of a batch to fail at once instead of
		// waiting for the same timeout, short enough to retry by hand.
		ttl = failureTTL
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, cached := range s.releases {
		if !now.Before(cached.expires) {
			delete(s.releases, name)
		}
	}
	if len(s.releases) < maxCachedReleases {
		s.releases[repo] = cachedRelease{release: found, err: err, expires: now.Add(ttl)}
	}
}

func (s *Store) findLatestRelease(ctx context.Context, repo string) (*release, error) {
	if repo == upstreamMirror {
		return s.readRelease(ctx, upstreamMirror)
	}
	found, err := s.readRelease(ctx, "https://github.com/"+repo)
	if repo != upstreamRepo {
		return found, err
	}
	if err != nil {
		mirrored, mirrorErr := s.latestRelease(ctx, upstreamMirror)
		if mirrorErr != nil {
			return nil, errors.Join(err, mirrorErr)
		}
		return mirrored, nil
	}
	return found, nil
}

func (s *Store) readRelease(ctx context.Context, repository string) (*release, error) {
	ctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	defer cancel()
	latest, err := s.server.LatestRelease(ctx, repository)
	if err != nil {
		return nil, fmt.Errorf("find latest release of %s: %w", repository, err)
	}
	version := "v" + strings.TrimPrefix(latest.Tag, "v")
	if latest.Draft || latest.Prerelease || !semver.IsValid(version) {
		return nil, fmt.Errorf("latest release of %s is not a stable version", repository)
	}
	checksums, err := s.readChecksums(ctx, latest.Assets)
	if err != nil && repository != "https://github.com/"+upstreamRepo {
		return nil, fmt.Errorf("read checksums of %s: %w", repository, err)
	}
	found := &release{
		version:         strings.TrimPrefix(semver.Canonical(version), "v"),
		packages:        make(map[string]*Package),
		missingChecksum: make(map[string]bool),
	}
	for _, asset := range latest.Assets {
		checksum := checksums[asset.Name]
		// Without a checksum a broken or altered download would go unnoticed.
		if !isArchive(asset.Name) || asset.Size <= 0 || asset.Size > maxArchiveSize {
			continue
		}
		if checksum == "" {
			found.missingChecksum[asset.Name] = true
			continue
		}
		urls := []string{asset.URL}
		if repository == "https://github.com/"+upstreamRepo {
			// Networks that let the API through may still block the file host.
			urls = append(urls, upstreamMirror+"/releases/download/"+latest.Tag+"/"+asset.Name)
		}
		found.packages[asset.Name] = &Package{
			Version: found.version, Name: asset.Name, Size: asset.Size, SHA256: checksum, urls: urls,
		}
	}
	return found, nil
}

func isArchive(name string) bool {
	return strings.HasPrefix(name, "nezha-agent_") && strings.HasSuffix(name, ".zip")
}

// readChecksums prefers the digests computed by the release server and reads
// the published list for the archives that have none.
func (s *Store) readChecksums(ctx context.Context, assets []frontend.Asset) (map[string]string, error) {
	checksums := make(map[string]string)
	listURL, incomplete := "", false
	for _, asset := range assets {
		if asset.Name == checksumsName {
			listURL = asset.URL
		}
		if !isArchive(asset.Name) {
			continue
		}
		if digest, ok := parseSHA256(strings.TrimPrefix(asset.Digest, "sha256:")); ok {
			checksums[asset.Name] = digest
		} else {
			incomplete = true
		}
	}
	if !incomplete || listURL == "" {
		return checksums, nil
	}
	response, err := s.server.Open(ctx, listURL)
	if err != nil {
		return checksums, err
	}
	defer response.Body.Close()
	lines := bufio.NewScanner(io.LimitReader(response.Body, maxChecksums))
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) != 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if digest, ok := parseSHA256(fields[0]); ok && isArchive(name) && checksums[name] == "" {
			checksums[name] = digest
		}
	}
	return checksums, lines.Err()
}

func parseSHA256(text string) (string, bool) {
	raw, err := hex.DecodeString(text)
	return hex.EncodeToString(raw), err == nil && len(raw) == sha256.Size
}

// Acquire returns the contents of pkg, which callers must not modify, and a
// function that must be called once they are no longer needed.
func (s *Store) Acquire(ctx context.Context, pkg *Package) ([]byte, func(), error) {
	// The checksum alone is only a claim until the download is verified: a
	// repository that lies about it must not fail another one's delivery.
	key := pkg.SHA256 + " " + pkg.urls[0]
	s.mu.Lock()
	entry := s.archives[key]
	if entry == nil {
		loadCtx, cancel := context.WithTimeout(context.Background(), downloadTimeout)
		entry = &archive{loaded: make(chan struct{}), cancel: cancel}
		s.archives[key] = entry
		go s.load(loadCtx, key, entry, pkg)
	}
	entry.users++
	if entry.idle != nil {
		entry.idle.Stop()
	}
	s.mu.Unlock()

	release := sync.OnceFunc(func() { s.release(key, entry) })
	select {
	case <-entry.loaded:
	case <-ctx.Done():
		release()
		return nil, nil, ctx.Err()
	}
	if entry.err != nil {
		release()
		return nil, nil, entry.err
	}
	return entry.data, release, nil
}

func (s *Store) release(key string, entry *archive) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry.users--
	if entry.users > 0 {
		return
	}
	select {
	case <-entry.loaded:
	default:
		// Nobody waits for this download any more. Forget it right away so the
		// next caller starts a new one; load returns the memory.
		entry.cancel()
		s.forgetLocked(key, entry)
		return
	}
	if entry.err != nil {
		return
	}
	entry.idle = time.AfterFunc(idleArchiveTTL, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if entry.users == 0 {
			s.forgetLocked(key, entry)
			s.freeLocked(entry)
		}
	})
	s.signalMemoryLocked()
}

func (s *Store) load(ctx context.Context, key string, entry *archive, pkg *Package) {
	defer entry.cancel()
	err := s.reserve(ctx, entry, pkg.Size)
	var data []byte
	if err == nil {
		data, err = s.download(ctx, pkg)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry.data, entry.err = data, err
	close(entry.loaded)
	if err != nil || entry.users == 0 {
		s.forgetLocked(key, entry)
		s.freeLocked(entry)
	}
}

// reserve waits until size more bytes of archives may be held in memory.
func (s *Store) reserve(ctx context.Context, entry *archive, size int64) error {
	for {
		s.mu.Lock()
		for key, other := range s.archives {
			if s.reserved+size <= maxArchiveMemory {
				break
			}
			if other.users == 0 {
				s.forgetLocked(key, other)
				s.freeLocked(other)
			}
		}
		if s.reserved+size <= maxArchiveMemory {
			s.reserved += size
			entry.reserved = size
			s.mu.Unlock()
			return nil
		}
		freed := s.memoryFreed
		s.mu.Unlock()
		select {
		case <-freed:
		case <-ctx.Done():
			return fmt.Errorf("wait for other agent updates to finish: %w", ctx.Err())
		}
	}
}

func (s *Store) forgetLocked(key string, entry *archive) {
	if s.archives[key] == entry {
		delete(s.archives, key)
	}
}

func (s *Store) freeLocked(entry *archive) {
	if entry.idle != nil {
		entry.idle.Stop()
	}
	s.reserved -= entry.reserved
	entry.reserved = 0
	s.signalMemoryLocked()
}

func (s *Store) signalMemoryLocked() {
	close(s.memoryFreed)
	s.memoryFreed = make(chan struct{})
}

func (s *Store) download(ctx context.Context, pkg *Package) ([]byte, error) {
	data := make([]byte, pkg.Size)
	var failures []error
	for _, address := range pkg.urls {
		err := s.fetch(ctx, address, pkg.SHA256, data)
		if err == nil {
			return data, nil
		}
		failures = append(failures, fmt.Errorf("download %s: %w", address, err))
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.Join(failures...)
}

func (s *Store) fetch(ctx context.Context, address, checksum string, data []byte) error {
	response, err := s.server.Open(ctx, address)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if _, err := io.ReadFull(response.Body, data); err != nil {
		return err
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != checksum {
		return errors.New("checksum mismatch")
	}
	return nil
}
