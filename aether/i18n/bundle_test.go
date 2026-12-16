package i18n

import (
	"context"
	"testing"

	"golang.org/x/text/language"
)

func newTestBundle(t *testing.T) *Bundle {
	t.Helper()
	b := NewBundle(language.English)
	b.Register(language.English, map[string]string{
		"greeting": "Hello, %s",
		"title":    "Welcome",
	})
	b.Register(language.Japanese, map[string]string{
		"greeting": "こんにちは、%s",
		// "title" intentionally missing — should fall back to English.
	})
	return b
}

func TestBundle_Lookup_Found(t *testing.T) {
	b := newTestBundle(t)
	msg, found := b.Lookup(language.Japanese, "greeting")
	if !found {
		t.Fatal("expected found=true for registered key")
	}
	if msg != "こんにちは、%s" {
		t.Errorf("msg = %q, want %q", msg, "こんにちは、%s")
	}
}

func TestBundle_Lookup_FallsBackToDefault(t *testing.T) {
	b := newTestBundle(t)
	msg, found := b.Lookup(language.Japanese, "title")
	if !found {
		t.Fatal("expected found=true via default-language fallback")
	}
	if msg != "Welcome" {
		t.Errorf("msg = %q, want %q (English fallback)", msg, "Welcome")
	}
}

func TestBundle_Lookup_MissingReturnsKey(t *testing.T) {
	b := newTestBundle(t)
	msg, found := b.Lookup(language.English, "nope.key")
	if found {
		t.Fatal("expected found=false for unregistered key")
	}
	if msg != "nope.key" {
		t.Errorf("msg = %q, want key echoed back", msg)
	}
}

func TestBundle_Lookup_UnknownLangFallsBackToDefault(t *testing.T) {
	b := newTestBundle(t)
	// French is not registered at all — direct Lookup should still resolve
	// via the default-language map (English).
	msg, found := b.Lookup(language.French, "greeting")
	if !found {
		t.Fatal("expected found=true via default-language fallback")
	}
	if msg != "Hello, %s" {
		t.Errorf("msg = %q, want English fallback %q", msg, "Hello, %s")
	}
}

func TestBundle_Lookup_MatchesVariantToRegistered(t *testing.T) {
	b := NewBundle(language.English)
	b.Register(language.BritishEnglish, map[string]string{
		"colour": "colour",
	})

	msg, found := b.Lookup(language.BritishEnglish, "colour")
	if !found {
		t.Fatalf("Lookup(en-GB) found=false, want true")
	}
	if msg != "colour" {
		t.Errorf("msg = %q, want %q", msg, "colour")
	}
}

func TestBundle_T_MissingKeyEchoesKey(t *testing.T) {
	b := newTestBundle(t)
	got := b.T(language.English, "missing.key")
	if got != "missing.key" {
		t.Errorf("T = %q, want key echo", got)
	}
}

func TestBundle_T_AppliesArgs(t *testing.T) {
	b := newTestBundle(t)
	got := b.T(language.English, "greeting", "world")
	if got != "Hello, world" {
		t.Errorf("got %q, want %q", got, "Hello, world")
	}
}

func TestGlobal_TLookup_BundleUnset(t *testing.T) {
	prev := Global()
	SetGlobal(nil)
	t.Cleanup(func() { SetGlobal(prev) })

	// With no bundle, TLookup consults built-in MessagesEN (if the key
	// exists there) and otherwise reports found=false.
	msg, found := TLookup(context.Background(), "totally.unknown.key")
	if found {
		t.Errorf("expected found=false, got msg=%q", msg)
	}
	if msg != "totally.unknown.key" {
		t.Errorf("msg = %q, want key echo", msg)
	}
}

func TestGlobal_TLookup_UsesContextLocale(t *testing.T) {
	b := newTestBundle(t)
	SetGlobal(b)
	t.Cleanup(func() { SetGlobal(nil) })

	ctx := WithLocale(context.Background(), language.Japanese)
	msg, found := TLookup(ctx, "greeting")
	if !found {
		t.Fatal("expected found=true")
	}
	if msg != "こんにちは、%s" {
		t.Errorf("msg = %q, want Japanese", msg)
	}
}

func TestBundle_Match_RegionalTagResolvesToRegisteredKey(t *testing.T) {
	b := NewBundle(language.English)
	RegisterDefaults(b)

	// Real browsers send "zh-CN", which x/text/language matches to
	// language.SimplifiedChinese with a synthetic -u-rg-cnzzzz extension.
	// Match and TLookup must return/use the registered key so Chinese
	// translations actually hit instead of falling back to English.
	zhCN := language.MustParse("zh-CN")
	if got := b.Match(zhCN); got != language.SimplifiedChinese {
		t.Fatalf("Match(zh-CN) = %v, want %v", got, language.SimplifiedChinese)
	}
	msg, found := b.Lookup(zhCN, MsgOK)
	if !found || msg != "成功" {
		t.Fatalf("Lookup(zh-CN, MsgOK) = (%q, %v), want (\"成功\", true)", msg, found)
	}
}
