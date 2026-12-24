// Package api holds the OpenAPI document of Hetchy's JSON API.
package api

import _ "embed"

// OpenAPI is api/openapi.yaml: the API's contract, which the handlers'
// tests validate every request and response against.
//
//go:embed openapi.yaml
var OpenAPI []byte
