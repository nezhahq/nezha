package agentrelease

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/nezhahq/nezha/pkg/frontend"
)

const (
	upstreamURL = "https://github.com/" + upstreamRepo
	linuxZip    = "nezha-agent_linux_amd64.zip"
)

// fakeServer serves releases by repository URL and files by address. A file
// without an entry fails; one with a gate waits for it or for cancellation.
type fakeServer struct {
	mu       sync.Mutex
	releases map[string]frontend.Release
	files    map[string][]byte
	gates    map[string]chan struct{}
	lookups  map[string]int
	opened   map[string]int
	canceled chan string
}

func newFakeServer() *fakeServer {
	return &fakeServer{
		releases: make(map[string]frontend.Release), files: make(map[string][]byte),
		gates: make(map[string]chan struct{}), lookups: make(map[string]int),
		opened: make(map[string]int), canceled: make(chan string, 8),
	}
}

func (f *fakeServer) LatestRelease(_ context.Context, repository string) (frontend.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups[repository]++
	release, ok := f.releases[repository]
	if !ok {
		return release, errors.New("release server unreachable")
	}
	return release, nil
}

func (f *fakeServer) Open(ctx context.Context, address string) (*http.Response, error) {
	f.mu.Lock()
	f.opened[address]++
	body, ok := f.files[address]
	gate := f.gates[address]
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			f.canceled <- address
			return nil, ctx.Err()
		}
	}
	if !ok {
		return nil, errors.New("file host unreachable")
	}
	return &http.Response{Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func (f *fakeServer) count(counts map[string]int, key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return counts[key]
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func assetFor(name, address string, data []byte) frontend.Asset {
	return frontend.Asset{Name: name, URL: address, Size: int64(len(data)), Digest: "sha256:" + digestOf(data)}
}

func TestLatestSelectsPlatformBuildAndSharesLookups(t *testing.T) {
	server := newFakeServer()
	server.releases[upstreamURL] = frontend.Release{Tag: "v2.13.0", Assets: []frontend.Asset{
		assetFor("nezha-agent_linux_arm64.zip", "https://files/arm64", []byte("arm64")),
		assetFor(linuxZip, "https://files/amd64", []byte("amd64 build")),
	}}
	store := newStore(server)

	pkg, err := store.Latest(t.Context(), "", "linux", "amd64")
	require.NoError(t, err)
	require.Equal(t, "2.13.0", pkg.Version)
	require.Equal(t, linuxZip, pkg.Name)
	require.EqualValues(t, len("amd64 build"), pkg.Size)
	require.Equal(t, digestOf([]byte("amd64 build")), pkg.SHA256)

	_, err = store.Latest(t.Context(), "", "linux", "arm64")
	require.NoError(t, err)
	_, err = store.Latest(t.Context(), "", "plan9", "amd64")
	require.ErrorContains(t, err, "no verifiable build")
	require.Equal(t, 1, server.count(server.lookups, upstreamURL), "one lookup must serve a whole batch")
}

func TestPackageNewerThan(t *testing.T) {
	pkg := &Package{Version: "2.13.0"}
	for version, newer := range map[string]bool{
		"2.12.9": true, "v2.12.9": true, "2.13.0-rc1": true, "2.13.0": false, "v2.13.0": false, "2.13.1": false, "10.0.0": false,
	} {
		require.Equal(t, newer, pkg.NewerThan(version), version)
	}
}

func TestLatestFallsBackToMirrorChecksums(t *testing.T) {
	archive := []byte("mirrored build")
	server := newFakeServer()
	server.releases[upstreamMirror] = frontend.Release{Tag: "v2.13.0", Assets: []frontend.Asset{
		{Name: linuxZip, URL: "https://mirror/amd64", Size: int64(len(archive))},
		{Name: "nezha-agent_linux_arm64.zip", URL: "https://mirror/arm64", Size: 5},
		{Name: checksumsName, URL: "https://mirror/checksums"},
	}}
	server.files["https://mirror/checksums"] = []byte("not a checksum line\n" + digestOf(archive) + "  " + linuxZip + "\n")
	server.files["https://mirror/amd64"] = archive
	store := newStore(server)

	pkg, err := store.Latest(t.Context(), "", "linux", "amd64")
	require.NoError(t, err)
	data, release, err := store.Acquire(t.Context(), pkg)
	require.NoError(t, err)
	defer release()
	require.Equal(t, archive, data)

	_, err = store.Latest(t.Context(), "", "linux", "arm64")
	require.ErrorContains(t, err, "no verifiable build", "a build without a checksum must not be offered")
}

func TestLatestRejectsUnusableReleases(t *testing.T) {
	good := assetFor(linuxZip, "https://files/amd64", []byte("build"))
	oversized := good
	oversized.Size = maxArchiveSize + 1
	for name, release := range map[string]frontend.Release{
		"prerelease": {Tag: "v3.0.0", Prerelease: true, Assets: []frontend.Asset{good}},
		"draft":      {Tag: "v3.0.0", Draft: true, Assets: []frontend.Asset{good}},
		"no version": {Tag: "nightly", Assets: []frontend.Asset{good}},
		"oversized":  {Tag: "v3.0.0", Assets: []frontend.Asset{oversized}},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeServer()
			server.releases["https://github.com/someone/fork"] = release
			_, err := newStore(server).Latest(t.Context(), "someone/fork", "linux", "amd64")
			require.Error(t, err)
		})
	}
}

// An agent names its own repository. It must select a GitHub repository and
// nothing else, and never be answered with a build of a different one.
func TestLatestCustomRepository(t *testing.T) {
	server := newFakeServer()
	server.releases[upstreamURL] = frontend.Release{Tag: "v2.13.0", Assets: []frontend.Asset{assetFor(linuxZip, "https://files/amd64", []byte("upstream"))}}
	server.releases[upstreamMirror] = server.releases[upstreamURL]
	store := newStore(server)

	_, err := store.Latest(t.Context(), "someone/fork", "linux", "amd64")
	require.ErrorContains(t, err, "unreachable")
	require.Zero(t, server.count(server.lookups, upstreamMirror))

	for _, repo := range []string{"fork", "a/b/c", "../x", "a/b?x=1", "a/b#c", "https://evil.example/a", "a b/c", "a/", "/b", "a@evil.example/b"} {
		_, err := store.Latest(t.Context(), repo, "linux", "amd64")
		require.ErrorContains(t, err, "invalid agent release repository", repo)
	}
}

func TestAcquireFallsBackToMirrorAndVerifiesContents(t *testing.T) {
	archive := []byte("genuine build")
	mirrored := upstreamMirror + "/releases/download/v2.13.0/" + linuxZip
	for name, test := range map[string]struct {
		primary, mirror []byte
		fails           bool
	}{
		"primary works":        {primary: archive},
		"primary unreachable":  {mirror: archive},
		"primary corrupted":    {primary: []byte("tampered xxxx"), mirror: archive},
		"primary truncated":    {primary: archive[:4], mirror: archive},
		"both corrupted":       {primary: []byte("tampered xxxx"), mirror: []byte("tampered yyyy"), fails: true},
		"no source at all":     {fails: true},
		"mirror not consulted": {primary: archive, mirror: []byte("tampered yyyy")},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeServer()
			server.releases[upstreamURL] = frontend.Release{Tag: "v2.13.0", Assets: []frontend.Asset{assetFor(linuxZip, "https://files/amd64", archive)}}
			if test.primary != nil {
				server.files["https://files/amd64"] = test.primary
			}
			if test.mirror != nil {
				server.files[mirrored] = test.mirror
			}
			store := newStore(server)
			pkg, err := store.Latest(t.Context(), "", "linux", "amd64")
			require.NoError(t, err)
			data, release, err := store.Acquire(t.Context(), pkg)
			if test.fails {
				require.Error(t, err)
				require.Zero(t, store.reserved, "a failed download must return its memory")
				require.Empty(t, store.archives)
				return
			}
			require.NoError(t, err)
			require.Equal(t, archive, data)
			release()
		})
	}
}

func packageFor(server *fakeServer, address string, data []byte) *Package {
	server.files[address] = data
	return &Package{Version: "1.0.0", Name: linuxZip, Size: int64(len(data)), SHA256: digestOf(data), urls: []string{address}}
}

func TestAcquireDownloadsOnceForConcurrentCallers(t *testing.T) {
	server := newFakeServer()
	pkg := packageFor(server, "https://files/a", []byte("shared"))
	gate := make(chan struct{})
	server.gates["https://files/a"] = gate
	store := newStore(server)

	var callers sync.WaitGroup
	for range 20 {
		callers.Go(func() {
			data, release, err := store.Acquire(context.Background(), pkg)
			if err != nil || string(data) != "shared" {
				t.Errorf("data=%q err=%v", data, err)
				return
			}
			release()
			release() // Releasing twice must not drop another caller's use.
		})
	}
	close(gate)
	callers.Wait()

	_, release, err := store.Acquire(t.Context(), pkg)
	require.NoError(t, err)
	release()
	require.Equal(t, 1, server.count(server.opened, "https://files/a"))
}

func TestAcquireCancelsDownloadNobodyWaitsFor(t *testing.T) {
	server := newFakeServer()
	pkg := packageFor(server, "https://files/a", []byte("slow"))
	server.gates["https://files/a"] = make(chan struct{})
	store := newStore(server)

	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	go func() { _, _, err := store.Acquire(ctx, pkg); finished <- err }()
	require.Eventually(t, func() bool { return server.count(server.opened, "https://files/a") == 1 }, 5*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-finished, context.Canceled)
	select {
	case <-server.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned download kept running")
	}
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.reserved == 0 && len(store.archives) == 0
	}, 5*time.Second, time.Millisecond)
}

func TestAcquireBoundsMemoryHeldByArchives(t *testing.T) {
	server := newFakeServer()
	store := newStore(server)
	contents := func(fill byte) []byte { return bytes.Repeat([]byte{fill}, maxArchiveSize) }
	first := packageFor(server, "https://files/1", contents(1))
	second := packageFor(server, "https://files/2", contents(2))
	third := packageFor(server, "https://files/3", contents(3))

	_, releaseFirst, err := store.Acquire(t.Context(), first)
	require.NoError(t, err)
	_, releaseSecond, err := store.Acquire(t.Context(), second)
	require.NoError(t, err)

	finished := make(chan error, 1)
	go func() {
		_, release, err := store.Acquire(context.Background(), third)
		if err == nil {
			release()
		}
		finished <- err
	}()
	select {
	case err := <-finished:
		t.Fatalf("a third archive was admitted beyond the limit: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	require.Zero(t, server.count(server.opened, "https://files/3"))

	releaseFirst() // An idle archive makes room; one in use never does.
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting download was not admitted after memory was freed")
	}
	store.mu.Lock()
	require.LessOrEqual(t, store.reserved, int64(maxArchiveMemory))
	store.mu.Unlock()
	releaseSecond()
}

func TestFailedLookupIsRememberedBriefly(t *testing.T) {
	server := newFakeServer()
	store := newStore(server)
	for range 3 {
		_, err := store.Latest(t.Context(), "", "linux", "amd64")
		require.ErrorContains(t, err, "unreachable")
	}
	require.Equal(t, 1, server.count(server.lookups, upstreamURL))

	store.mu.Lock()
	remembered := store.releases[upstreamRepo]
	require.LessOrEqual(t, time.Until(remembered.expires), failureTTL)
	remembered.expires = time.Now()
	store.releases[upstreamRepo] = remembered
	store.mu.Unlock()
	server.mu.Lock()
	server.releases[upstreamURL] = frontend.Release{Tag: "v2.13.0", Assets: []frontend.Asset{assetFor(linuxZip, "https://files/amd64", []byte("build"))}}
	server.mu.Unlock()
	_, err := store.Latest(t.Context(), "", "linux", "amd64")
	require.NoError(t, err)
}

func TestResolveRepository(t *testing.T) {
	for _, tc := range []struct{ source, repo, want string }{
		{"", "", upstreamRepo}, {"github", upstreamRepo, upstreamRepo},
		{"atomgit", mirrorRepo, upstreamMirror}, {"atomgit", "", upstreamMirror},
		{"", "someone/fork", "someone/fork"}, {"github", "someone/fork", "someone/fork"},
		{"", mirrorRepo, ""}, {"atomgit", upstreamRepo, ""}, {"atomgit", "someone/fork", ""},
		{"github", "unknown/fork", ""}, {"github", upstreamMirror, ""}, {"other", upstreamRepo, ""},
	} {
		got, err := ResolveRepository(tc.source, tc.repo, []string{"someone/fork", upstreamMirror})
		require.Equal(t, tc.want, got, "%+v", tc)
		require.Equal(t, tc.want == "", err != nil, "%+v", tc)
	}
	_, err := ResolveRepository("github", "someone/fork", nil)
	require.Error(t, err)
}

func TestLatestUsesAtomGitDirectly(t *testing.T) {
	server := newFakeServer()
	server.releases[upstreamMirror] = frontend.Release{Tag: "v2.13.0", Assets: []frontend.Asset{assetFor(linuxZip, "https://mirror/linux", []byte("build"))}}
	repo, err := ResolveRepository("atomgit", mirrorRepo, nil)
	require.NoError(t, err)
	pkg, err := newStore(server).Latest(t.Context(), repo, "linux", "amd64")
	require.NoError(t, err)
	require.Equal(t, []string{"https://mirror/linux"}, pkg.urls)
	require.Zero(t, server.count(server.lookups, upstreamURL))
}

func TestLatestMirrorRequiresMatchingVerifiableBuild(t *testing.T) {
	build := []byte("build")
	good := assetFor(linuxZip, "https://mirror/linux", build)
	for name, tc := range map[string]struct {
		repo, tag           string
		asset               frontend.Asset
		brokenList, success bool
	}{
		"missing digest":                    {upstreamRepo, "v2.13.0", good, false, true},
		"unreachable checksums":             {upstreamRepo, "v2.13.0", good, true, true},
		"older version":                     {upstreamRepo, "v2.12.9", good, false, false},
		"different version on list failure": {upstreamRepo, "v2.14.0", good, true, false},
		"wrong platform":                    {upstreamRepo, "v2.13.0", assetFor("nezha-agent_linux_arm64.zip", "https://mirror/arm64", build), false, false},
		"unverified mirror":                 {upstreamRepo, "v2.13.0", frontend.Asset{Name: linuxZip, URL: good.URL, Size: 5}, false, false},
		"custom repository":                 {"someone/fork", "v2.13.0", good, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeServer()
			github := frontend.Release{Tag: "v2.13.0", Assets: []frontend.Asset{{Name: linuxZip, URL: "https://files/linux", Size: 5}}}
			if tc.brokenList {
				github.Assets = append(github.Assets, frontend.Asset{Name: checksumsName, URL: "https://files/list"})
			}
			server.releases["https://github.com/"+tc.repo] = github
			server.releases[upstreamMirror] = frontend.Release{Tag: tc.tag, Assets: []frontend.Asset{tc.asset}}
			store := newStore(server)
			for range 2 {
				pkg, err := store.Latest(t.Context(), tc.repo, "linux", "amd64")
				if tc.success {
					require.NoError(t, err)
					require.Equal(t, digestOf(build), pkg.SHA256)
					require.Equal(t, []string{good.URL}, pkg.urls)
				} else {
					require.Error(t, err)
					require.Nil(t, pkg)
				}
			}
			require.Equal(t, 1, server.count(server.lookups, "https://github.com/"+tc.repo))
			if tc.repo == upstreamRepo {
				require.Equal(t, 1, server.count(server.lookups, upstreamMirror))
			} else {
				require.Zero(t, server.count(server.lookups, upstreamMirror))
			}
		})
	}
}
