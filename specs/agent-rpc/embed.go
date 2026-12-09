// Package agentrpc embeds the agent-rpc contract files so Go code and tests read the
// exact bytes the Rust side reads from disk. The contract itself lives in the JSON
// files next to this one; protocol.Tools() is the typed view of tools/*.json.
package agentrpc

import "embed"

// ToolsFS holds the tool catalogue, one tools/<canonical name>.json per operation.
//
//go:embed tools/*.json
var ToolsFS embed.FS

// GoldenVectors is golden_vectors.json: canonical wire frames both sides must accept.
//
//go:embed golden_vectors.json
var GoldenVectors []byte
