package singleton

import (
	"regexp"
	"testing"
)

var archiveSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// The release build downloads every built-in frontend's dist.zip by version
// and embeds it into the official dashboard. Most of these repositories belong
// to third parties whose release assets can be replaced after publishing, so
// each entry must pin the archive's SHA-256; script/fetch-frontends.sh refuses
// to embed an archive that does not match.
func TestBuiltInFrontendTemplatesPinArchiveSHA256(t *testing.T) {
	originalTemplates := FrontendTemplates
	t.Cleanup(func() { FrontendTemplates = originalTemplates })

	if err := InitFrontendTemplates(); err != nil {
		t.Fatalf("load built-in frontend templates: %v", err)
	}
	if len(FrontendTemplates) == 0 {
		t.Fatal("no built-in frontend templates loaded")
	}

	for _, template := range FrontendTemplates {
		if template.Path == "" || template.Repository == "" || template.Version == "" {
			t.Errorf("template %+v must set path, repository and version", template)
		}
		if !archiveSHA256Pattern.MatchString(template.SHA256) {
			t.Errorf("template %q (%s %s) sha256 = %q, want 64 lowercase hex characters", template.Path, template.Repository, template.Version, template.SHA256)
		}
	}
}
