// Package openapi exposes the pinned native V2 contract used by conformance.
package openapi

import _ "embed"

//go:embed v2.4.5.json
var v245 string

// Reference returns the pinned OpenCode V2.4.5 OpenAPI document.
func Reference() string { return v245 }
