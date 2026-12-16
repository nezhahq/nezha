//go:build !windows

package script

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The stand-in yq prints the template rows prepared by the test, so the test
// does not depend on which yq (if any) the machine has installed.
const stubYq = `#!/bin/sh
cat "$STUB_DIR/templates.tsv"
`

// The stand-in curl serves the prepared archive and records the URL.
const stubFrontendCurl = `#!/bin/sh
output=""
url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) output="$2"; shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
printf '%s\n' "$url" >>"$STUB_DIR/requested_urls"
cp "$STUB_DIR/served.zip" "$output"
`

type frontendFetchFixture struct {
	rootDir string
	stubDir string
	archive []byte
}

func newFrontendFetchFixture(t *testing.T) frontendFetchFixture {
	t.Helper()
	rootDir, stubDir := t.TempDir(), t.TempDir()

	script, err := os.ReadFile("fetch-frontends.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "script"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "script", "fetch-frontends.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "cmd", "dashboard"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"yq": stubYq, "curl": stubFrontendCurl} {
		if err := os.WriteFile(filepath.Join(stubDir, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	var archive strings.Builder
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("<html>frontend</html>")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stubDir, "served.zip"), []byte(archive.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return frontendFetchFixture{rootDir: rootDir, stubDir: stubDir, archive: []byte(archive.String())}
}

func (f frontendFetchFixture) archiveSHA256() string {
	sum := sha256.Sum256(f.archive)
	return hex.EncodeToString(sum[:])
}

func (f frontendFetchFixture) run(t *testing.T, templateRows ...string) (string, error) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.stubDir, "templates.tsv"), []byte(strings.Join(templateRows, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(f.rootDir, "script", "fetch-frontends.sh"))
	cmd.Env = append(os.Environ(),
		"PATH="+f.stubDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+f.stubDir,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func templateRow(path, version, archiveSHA256 string) string {
	return strings.Join([]string{path, "https://github.com/example/frontend", version, archiveSHA256}, "\t")
}

func TestFetchFrontendsEmbedsArchiveMatchingPinnedSHA256(t *testing.T) {
	fixture := newFrontendFetchFixture(t)

	output, err := fixture.run(t, templateRow("user-dist", "v1.0.0", fixture.archiveSHA256()))
	if err != nil {
		t.Fatalf("fetch-frontends failed: %v\n%s", err, output)
	}

	index, err := os.ReadFile(filepath.Join(fixture.rootDir, "cmd", "dashboard", "user-dist", "index.html"))
	if err != nil {
		t.Fatalf("frontend was not extracted: %v\n%s", err, output)
	}
	if string(index) != "<html>frontend</html>" {
		t.Fatalf("extracted index.html = %q", index)
	}
	urls, err := os.ReadFile(filepath.Join(fixture.stubDir, "requested_urls"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(urls)); got != "https://github.com/example/frontend/releases/download/v1.0.0/dist.zip" {
		t.Fatalf("downloaded %q, want the pinned version's dist.zip", got)
	}
}

func TestFetchFrontendsRejectsArchiveThatDoesNotMatchPinnedSHA256(t *testing.T) {
	fixture := newFrontendFetchFixture(t)
	existing := filepath.Join(fixture.rootDir, "cmd", "dashboard", "user-dist")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(existing, "index.html"), []byte("previous"), 0o600); err != nil {
		t.Fatal(err)
	}

	output, err := fixture.run(t, templateRow("user-dist", "v1.0.0", strings.Repeat("0", 64)))
	if err == nil {
		t.Fatalf("fetch-frontends embedded an archive whose SHA-256 does not match:\n%s", output)
	}
	if !strings.Contains(output, "SHA-256 mismatch") {
		t.Fatalf("failure does not explain the checksum mismatch:\n%s", output)
	}
	index, err := os.ReadFile(filepath.Join(existing, "index.html"))
	if err != nil || string(index) != "previous" {
		t.Fatalf("rejected archive replaced the existing frontend (content %q, err %v)", index, err)
	}
}

func TestFetchFrontendsRejectsTemplateWithoutPinnedSHA256(t *testing.T) {
	fixture := newFrontendFetchFixture(t)

	output, err := fixture.run(t, templateRow("user-dist", "v1.0.0", ""))
	if err == nil {
		t.Fatalf("fetch-frontends accepted a template without sha256:\n%s", output)
	}
	if !strings.Contains(output, "sha256") {
		t.Fatalf("failure does not name the missing sha256:\n%s", output)
	}
	if _, err := os.Stat(filepath.Join(fixture.rootDir, "cmd", "dashboard", "user-dist")); !os.IsNotExist(err) {
		t.Fatalf("frontend without a pinned checksum was extracted (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.stubDir, "requested_urls")); !os.IsNotExist(err) {
		t.Fatalf("archive was downloaded before the template was validated (err=%v)", err)
	}
}
