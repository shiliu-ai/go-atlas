package i18n

import (
	"fmt"

	"golang.org/x/text/language"
)

// Bundle holds translations for multiple languages and provides
// message lookup with best-match language negotiation.
//
// All Register calls must happen before the bundle is used for translation
// (i.e., before serving requests). After registration is complete, all
// methods are safe for concurrent use without locking.
type Bundle struct {
	defaultLang language.Tag
	supported   []language.Tag
	matcher     language.Matcher
	messages    map[language.Tag]map[string]string
}

// NewBundle creates a new translation bundle with the given default language.
func NewBundle(defaultLang language.Tag) *Bundle {
	return &Bundle{
		defaultLang: defaultLang,
		supported:   []language.Tag{defaultLang},
		matcher:     language.NewMatcher([]language.Tag{defaultLang}),
		messages:    make(map[language.Tag]map[string]string),
	}
}

// Register adds or merges messages for the given language.
// Existing keys are overwritten.
//
// Must be called before the bundle is used for translation (before serving).
func (b *Bundle) Register(lang language.Tag, messages map[string]string) {
	if _, ok := b.messages[lang]; !ok {
		b.messages[lang] = make(map[string]string, len(messages))
		if lang != b.defaultLang {
			b.supported = append(b.supported, lang)
			b.matcher = language.NewMatcher(b.supported)
		}
	}

	for k, v := range messages {
		b.messages[lang][k] = v
	}
}

// DefaultLang returns the bundle's default language.
func (b *Bundle) DefaultLang() language.Tag {
	return b.defaultLang
}

// Match returns the best supported language tag (from the registered set) for
// the given preferred tags. Uses the matched index rather than the raw tag
// returned by language.Matcher.Match, because Matcher.Match synthesizes
// regional extensions (e.g. zh-Hans-u-rg-cnzzzz for zh-CN) that would miss
// exact map lookups against the registered tag (language.SimplifiedChinese).
func (b *Bundle) Match(preferred ...language.Tag) language.Tag {
	_, idx, _ := b.matcher.Match(preferred...)
	return b.supported[idx]
}

// T translates a message key for lang (negotiating regional variants such as
// zh-CN via Match), falling back to the default language and finally echoing
// key if unregistered. Optional args are formatted with fmt.Sprintf.
func (b *Bundle) T(lang language.Tag, key string, args ...any) string {
	msg, _ := b.Lookup(lang, key)
	return applyArgs(msg, args)
}

// Lookup resolves lang to the best registered locale and looks up key, falling
// back to the default language. When found is false, msg is key itself.
// No fmt.Sprintf formatting is applied; use T when passing format arguments.
func (b *Bundle) Lookup(lang language.Tag, key string) (msg string, found bool) {
	if msgs, ok := b.messages[lang]; ok {
		if m, ok := msgs[key]; ok {
			return m, true
		}
	} else if matched := b.Match(lang); matched != lang {
		if msgs, ok := b.messages[matched]; ok {
			if m, ok := msgs[key]; ok {
				return m, true
			}
		}
	}
	if lang != b.defaultLang {
		if msgs, ok := b.messages[b.defaultLang]; ok {
			if m, ok := msgs[key]; ok {
				return m, true
			}
		}
	}
	return key, false
}

func applyArgs(msg string, args []any) string {
	if len(args) == 0 {
		return msg
	}
	return fmt.Sprintf(msg, args...)
}
