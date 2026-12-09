// Package docs carries the documents the binary embeds from this directory.
package docs

import _ "embed"

// Changelog is docs/changelog.md: the release notes the admin's Change logs page shows
// (addendum 003-C). It is parsed by internal/changelog.
//
//go:embed changelog.md
var Changelog string
