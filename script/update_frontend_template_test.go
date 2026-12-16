//go:build !windows

package script

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The stand-in curl serves the prepared archive for release downloads and the
// prepared JSON for GitHub API requests.
const stubUpdateCurl = `#!/bin/sh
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
case "$url" in
  https://api.github.com/*) cat "$STUB_DIR/release.json" ;;
  *) cp "$STUB_DIR/served.zip" "$output" ;;
esac
`

const frontendTemplatesBeforeUpdate = `- path: "admin-dist"
  name: "OfficialAdmin"
  repository: "https://github.com/example/admin"
  author: "example"
  version: "v1.0.0"
  sha256: "1111111111111111111111111111111111111111111111111111111111111111"
  is_admin: true
  is_official: true
- path: "theme-dist"
  name: "Theme"
  repository: "https://github.com/example/theme"
  author: "example"
  version: "v0.1.0"
`

type frontendTemplateUpdateFixture struct {
	rootDir       string
	stubDir       string
	archiveSHA256 string
}

func newFrontendTemplateUpdateFixture(t *testing.T, releaseDigest string) frontendTemplateUpdateFixture {
	t.Helper()
	rootDir, stubDir := t.TempDir(), t.TempDir()

	script, err := os.ReadFile("update-frontend-template.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"script", filepath.Join("service", "singleton")} {
		if err := os.MkdirAll(filepath.Join(rootDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(rootDir, "script", "update-frontend-template.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "service", "singleton", "frontend-templates.yaml"), []byte(frontendTemplatesBeforeUpdate), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stubDir, "curl"), []byte(stubUpdateCurl), 0o700); err != nil {
		t.Fatal(err)
	}

	archive := []byte("new release archive")
	if err := os.WriteFile(filepath.Join(stubDir, "served.zip"), archive, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive)
	archiveSHA256 := hex.EncodeToString(sum[:])
	if releaseDigest == "" {
		releaseDigest = "sha256:" + archiveSHA256
	}
	release := `{"tag_name": "v2.0.0", "assets": [{"name": "dist.zip", "size": 19,
  "digest": "` + releaseDigest + `"}]}`
	if err := os.WriteFile(filepath.Join(stubDir, "release.json"), []byte(release), 0o600); err != nil {
		t.Fatal(err)
	}
	return frontendTemplateUpdateFixture{rootDir: rootDir, stubDir: stubDir, archiveSHA256: archiveSHA256}
}

func (f frontendTemplateUpdateFixture) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(f.rootDir, "script", "update-frontend-template.sh")}, args...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+f.stubDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_DIR="+f.stubDir,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (f frontendTemplateUpdateFixture) templates(t *testing.T) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(f.rootDir, "service", "singleton", "frontend-templates.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestUpdateFrontendTemplatePinsNewVersionAndArchiveSHA256(t *testing.T) {
	fixture := newFrontendTemplateUpdateFixture(t, "")

	output, err := fixture.run(t, "admin-dist", "v2.0.0")
	if err != nil {
		t.Fatalf("update failed: %v\n%s", err, output)
	}

	want := strings.Replace(frontendTemplatesBeforeUpdate,
		"  version: \"v1.0.0\"\n  sha256: \"1111111111111111111111111111111111111111111111111111111111111111\"\n",
		"  version: \"v2.0.0\"\n  sha256: \""+fixture.archiveSHA256+"\"\n", 1)
	if got := fixture.templates(t); got != want {
		t.Fatalf("templates after update:\n%s\nwant:\n%s", got, want)
	}
	urls, err := os.ReadFile(filepath.Join(fixture.stubDir, "requested_urls"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(urls), "https://github.com/example/admin/releases/download/v2.0.0/dist.zip") {
		t.Fatalf("did not download the new version's dist.zip:\n%s", urls)
	}
}

func TestUpdateFrontendTemplateAddsMissingSHA256(t *testing.T) {
	fixture := newFrontendTemplateUpdateFixture(t, "")

	output, err := fixture.run(t, "theme-dist", "v2.0.0")
	if err != nil {
		t.Fatalf("update failed: %v\n%s", err, output)
	}

	want := strings.Replace(frontendTemplatesBeforeUpdate,
		"  version: \"v0.1.0\"\n",
		"  version: \"v2.0.0\"\n  sha256: \""+fixture.archiveSHA256+"\"\n", 1)
	if got := fixture.templates(t); got != want {
		t.Fatalf("templates after update:\n%s\nwant:\n%s", got, want)
	}
}

func TestUpdateFrontendTemplateRejectsArchiveThatDiffersFromReleaseDigest(t *testing.T) {
	fixture := newFrontendTemplateUpdateFixture(t, "sha256:"+strings.Repeat("0", 64))

	output, err := fixture.run(t, "admin-dist", "v2.0.0")
	if err == nil {
		t.Fatalf("update accepted an archive that differs from the release digest:\n%s", output)
	}
	if !strings.Contains(output, "does not match the release digest") {
		t.Fatalf("failure does not explain the digest mismatch:\n%s", output)
	}
	if got := fixture.templates(t); got != frontendTemplatesBeforeUpdate {
		t.Fatalf("templates changed after a rejected update:\n%s", got)
	}
}

func TestUpdateFrontendTemplateRejectsUnknownPath(t *testing.T) {
	fixture := newFrontendTemplateUpdateFixture(t, "")

	output, err := fixture.run(t, "missing-dist", "v2.0.0")
	if err == nil {
		t.Fatalf("update accepted an unknown template path:\n%s", output)
	}
	if !strings.Contains(output, `no frontend template with path "missing-dist"`) {
		t.Fatalf("failure does not name the unknown path:\n%s", output)
	}
	if _, err := os.Stat(filepath.Join(fixture.stubDir, "requested_urls")); !os.IsNotExist(err) {
		t.Fatalf("downloaded an archive for an unknown template (err=%v)", err)
	}
	if got := fixture.templates(t); got != frontendTemplatesBeforeUpdate {
		t.Fatalf("templates changed after a rejected update:\n%s", got)
	}
}
