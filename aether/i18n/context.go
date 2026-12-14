package i18n

import (
	"context"

	"golang.org/x/text/language"
)

type (
	localeContextKey struct{}
	bundleContextKey struct{}
)

// WithLocale returns a new context with the given language tag.
func WithLocale(ctx context.Context, lang language.Tag) context.Context {
	return context.WithValue(ctx, localeContextKey{}, lang)
}

// LocaleFromContext extracts the language tag from the context.
// Returns language.Und if not set.
func LocaleFromContext(ctx context.Context) language.Tag {
	if ctx == nil {
		return language.Und
	}
	if lang, ok := ctx.Value(localeContextKey{}).(language.Tag); ok {
		return lang
	}
	return language.Und
}

// WithBundle attaches an i18n Bundle to the context so translation lookups
// prefer the request's Bundle over the process-global singleton.
func WithBundle(ctx context.Context, b *Bundle) context.Context {
	return context.WithValue(ctx, bundleContextKey{}, b)
}

// BundleFromContext extracts the i18n Bundle from the context, or nil if absent.
func BundleFromContext(ctx context.Context) *Bundle {
	if ctx == nil {
		return nil
	}
	if b, ok := ctx.Value(bundleContextKey{}).(*Bundle); ok {
		return b
	}
	return nil
}
