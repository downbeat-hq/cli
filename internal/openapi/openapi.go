// Package openapi holds the public description of the Downbeat API that the
// downbeat command is built with.
package openapi

import _ "embed"

// JSON is what the app serves at /api/v1/openapi.json. CLAUDE.md says how to
// refresh it.
//
//go:embed openapi.json
var JSON []byte
