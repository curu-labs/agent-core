package protocol

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// CoreVersion is the agent-core release this module belongs to. It is reported to
// runners as `server_version` and must equal [workspace.package].version in
// crates/Cargo.toml (enforced by TestCoreVersionMatchesCrates).
const CoreVersion = "0.2.1"

// ProtocolVersion is the agent-rpc wire protocol spoken by this release.
//
// Compatibility rules (specs/agent-rpc/README.md):
//   - new parameters are optional, so a minor bump never breaks an older peer;
//   - a new tool comes with a new capability, so an older runner simply lacks it;
//   - anything incompatible bumps the major version, and the control plane keeps
//     accepting the previous major for one release cycle.
const ProtocolVersion = "1.1"

// LegacyProtocolVersion is assumed for runners that predate version negotiation
// (agent-core v0.1.x), which send no `protocol_version` at all.
const LegacyProtocolVersion = "1.0"

// SupportedProtocolMajors lists the runner protocol majors this control plane accepts.
// When the major is bumped, keep the previous one here for one release cycle.
var SupportedProtocolMajors = []int{1}

// CodeProtocolUnsupported rejects `runner.register` from a runner whose protocol
// major the control plane does not speak.
const CodeProtocolUnsupported = -32010

// ParseProtocolVersion parses "MAJOR.MINOR" (a trailing ".PATCH" is tolerated).
func ParseProtocolVersion(v string) (major, minor int, err error) {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, fmt.Errorf("invalid protocol version %q: want MAJOR.MINOR", v)
	}
	if major, err = strconv.Atoi(parts[0]); err != nil || major < 0 {
		return 0, 0, fmt.Errorf("invalid protocol version %q", v)
	}
	if minor, err = strconv.Atoi(parts[1]); err != nil || minor < 0 {
		return 0, 0, fmt.Errorf("invalid protocol version %q", v)
	}
	return major, minor, nil
}

// EffectiveProtocolVersion maps the empty version of a pre-negotiation runner to 1.0.
func EffectiveProtocolVersion(v string) string {
	if strings.TrimSpace(v) == "" {
		return LegacyProtocolVersion
	}
	return strings.TrimSpace(v)
}

// ProtocolAtLeast reports whether v (empty meaning 1.0) is at least want. Both must
// share a major; an unparsable v never satisfies the check.
func ProtocolAtLeast(v, want string) bool {
	maj, min, err := ParseProtocolVersion(EffectiveProtocolVersion(v))
	if err != nil {
		return false
	}
	wMaj, wMin, err := ParseProtocolVersion(want)
	if err != nil {
		return false
	}
	return maj > wMaj || (maj == wMaj && min >= wMin)
}

// ProtocolRejection is the error data attached to a CodeProtocolUnsupported response.
type ProtocolRejection struct {
	RunnerProtocolVersion string `json:"runner_protocol_version"`
	ServerProtocolVersion string `json:"server_protocol_version"`
	SupportedMajors       []int  `json:"supported_majors"`
	ServerVersion         string `json:"server_version"`
	Upgrade               string `json:"upgrade"` // "runner" or "server"
}

// CheckRunnerProtocol accepts a runner protocol version whose major is supported and
// otherwise returns the RpcError sent back during registration, telling the operator
// which side to upgrade.
func CheckRunnerProtocol(runnerVersion string) *RpcError {
	v := EffectiveProtocolVersion(runnerVersion)
	major, _, err := ParseProtocolVersion(v)
	if err != nil {
		return &RpcError{Code: CodeInvalidParams, Message: err.Error()}
	}
	lowest, highest := SupportedProtocolMajors[0], SupportedProtocolMajors[0]
	for _, m := range SupportedProtocolMajors {
		if m == major {
			return nil
		}
		lowest, highest = min(lowest, m), max(highest, m)
	}
	rej := ProtocolRejection{
		RunnerProtocolVersion: v,
		ServerProtocolVersion: ProtocolVersion,
		SupportedMajors:       SupportedProtocolMajors,
		ServerVersion:         CoreVersion,
	}
	var msg string
	if major < lowest {
		rej.Upgrade = "runner"
		msg = fmt.Sprintf("vcoder-runner speaks agent-rpc %s but this control plane (agent-core %s) requires protocol %d.x; upgrade vcoder-runner to the agent-core %s release", v, CoreVersion, highest, CoreVersion)
	} else {
		rej.Upgrade = "server"
		msg = fmt.Sprintf("vcoder-runner speaks agent-rpc %s but this control plane (agent-core %s) only supports protocol %d.x; upgrade the control plane or pin an older vcoder-runner", v, CoreVersion, highest)
	}
	data, _ := json.Marshal(rej)
	return &RpcError{Code: CodeProtocolUnsupported, Message: msg, Data: data}
}
