package i18n

import (
	"io/fs"
	"regexp"
	"slices"
	"testing"

	"github.com/leonelquinteros/gotext"
)

func TestEmbeddedFormatStrings(t *testing.T) {
	// xgettext -C does not mark Go-specific formats such as %v for msgfmt.
	// Compare the ordered directives actually passed to Sprintf and Errorf.
	directive := regexp.MustCompile(`%%|%[+#0 \-]*(?:\d+|\*)?(?:\.(?:\d+|\*))?[a-zA-Z]|%`)
	catalogs, err := fs.Glob(Translations, "translations/*/LC_MESSAGES/nezha.mo")
	if err != nil || len(catalogs) == 0 {
		t.Fatalf("cannot find embedded catalogs: %v", err)
	}
	for _, file := range catalogs {
		mo := gotext.NewMoFS(Translations)
		mo.ParseFile(file)
		messages := mo.GetDomain().GetTranslations()
		if len(messages) == 0 {
			t.Errorf("%s: no messages parsed", file)
		}
		for id, message := range messages {
			if id == "" { // gettext headers
				continue
			}
			want := directive.FindAllString(id, -1)
			for _, text := range message.Trs {
				if got := directive.FindAllString(text, -1); !slices.Equal(got, want) {
					t.Errorf("%s: %q translated as %q: got %q, want %q", file, id, text, got, want)
				}
			}
		}
	}
}

func TestI18n(t *testing.T) {
	const testStr = "database error"

	t.Run("SwitchLocale", func(t *testing.T) {
		loc := NewLocalizer("zh_CN", "nezha", "translations", Translations)
		translated := loc.T(testStr)
		if translated != "数据库错误" {
			t.Fatalf("expected %s, but got %s", "数据库错误", translated)
		}

		loc.AppendIntl("zh_TW")
		loc.SetLanguage("zh_TW")
		translated = loc.T(testStr)
		if translated != "資料庫錯誤" {
			t.Fatalf("expected %s, but got %s", "資料庫錯誤", translated)
		}
	})

	t.Run("Fallback", func(t *testing.T) {
		loc := NewLocalizer("invalid", "nezha", "translations", Translations)
		fallbackStr := loc.T(testStr)
		if fallbackStr != testStr {
			t.Fatalf("expected %s, but got %s", testStr, fallbackStr)
		}
	})
}
