package paysplit

import _ "embed"

// OpenAPISpec embeds the hand-written OpenAPI 3.1 contract so /openapi.yaml and /docs
// work reliably in every deployment environment without external file paths.
//
//go:embed openapi.yaml
var OpenAPISpec []byte
