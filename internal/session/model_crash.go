package session

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// ModelCrashFatalSignature is the exact fatal line captured from an OpenCode
// session after the local model process crashed. Keep this intentionally
// narrow: connection, transport, and generic model errors belong to the
// infrastructure watchdog or ordinary agent error handling.
const ModelCrashFatalSignature = "The model has crashed without additional information. (Exit code: null)"

// ModelParserFatalSignature is the exact LM Studio/OpenCode protocol failure
// observed when the configured Jinja template rejects a later system message.
// All three fragments are required so unrelated HTTP 400 responses do not
// trigger session recycling.
const (
	ModelParserHTTP400Signature = "Engine protocol predict request returned 400"
	ModelParserFatalSignature   = "Unable to generate parser for this template. Automatic parser generation failed"
	ModelParserSystemSignature  = "System message must be at the beginning."
)

var (
	ansiEscapePattern           = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))`)
	openCodeModeModelPattern    = regexp.MustCompile(`^(?:[[:^alnum:]]+\s*)?(?:Build|Plan)\s*·\s*.+\s+\(local(?:,\s*[^)]+)?\)(?:\s+.+)?$`)
	openCodeLocalSourcePattern  = regexp.MustCompile(`^[[:alnum:]][[:alnum:] ._+/-]*\s+\(local(?:,\s*[^)]+)?\)$`)
	openCodeWorkspacePattern    = regexp.MustCompile(`^(?:~[/\\]|/|[[:alpha:]]:[/\\])`)
	modelParserFatalPattern     = regexp.MustCompile(`Unable to generate parser for this template[.] Automatic[[:space:]│┃┆┊]*parser generation failed`)
	modelParserSystemPattern    = regexp.MustCompile(`System[[:space:]│┃┆┊]*message must be at the beginning[.]`)
	ModelCrashFatalFingerprint  = fingerprintModelCrash(ModelCrashFatalSignature)
	ModelParserFatalFingerprint = fingerprintModelCrash(ModelParserHTTP400Signature + "\n" +
		ModelParserFatalSignature + "\n" + ModelParserSystemSignature)
)

// DetectModelCrash reports the stable fingerprint of a captured fatal
// signature. ANSI escapes and surrounding UI decoration are allowed, but each
// semantic message remains intentionally exact.
func DetectModelCrash(output string) (string, bool) {
	clean := ansiEscapePattern.ReplaceAllString(output, "")
	if fingerprint, ok := detectModelParserFatal(clean); ok {
		return fingerprint, true
	}
	index := strings.LastIndex(clean, ModelCrashFatalSignature)
	if index < 0 {
		return "", false
	}
	// A fatal line retained in scrollback must not override newer successful
	// model output. Ignore only the captured OpenCode footer chrome; any other
	// meaningful line is newer progress.
	suffix := clean[index+len(ModelCrashFatalSignature):]
	for _, line := range strings.Split(suffix, "\n") {
		if !isOpenCodeModelCrashChrome(line) {
			return "", false
		}
	}
	return ModelCrashFatalFingerprint, true
}

func detectModelParserFatal(clean string) (string, bool) {
	httpIndex := strings.LastIndex(clean, ModelParserHTTP400Signature)
	if httpIndex < 0 {
		return "", false
	}
	parserMatch := modelParserFatalPattern.FindStringIndex(clean[httpIndex:])
	if parserMatch == nil {
		return "", false
	}
	parserIndex := httpIndex + parserMatch[0]
	systemMatch := modelParserSystemPattern.FindStringIndex(clean[parserIndex:])
	if systemMatch == nil {
		return "", false
	}
	systemEnd := parserIndex + systemMatch[1]
	// The protocol error is JSON rendered across wrapped terminal lines. Ignore
	// the remainder of the line containing the final exact fragment, then apply
	// the same current-vs-stale scrollback rule used for a process crash.
	suffixStart := systemEnd
	if newline := strings.IndexByte(clean[systemEnd:], '\n'); newline >= 0 {
		suffixStart = systemEnd + newline + 1
	} else {
		suffixStart = len(clean)
	}
	for _, line := range strings.Split(clean[suffixStart:], "\n") {
		if !isOpenCodeModelCrashChrome(line) {
			return "", false
		}
	}
	return ModelParserFatalFingerprint, true
}

func isOpenCodeModelCrashChrome(line string) bool {
	trimmed := strings.TrimSpace(strings.Trim(line, "│┃┆┊┌┐└┘├┤┬┴┼─━╭╮╰╯╹▀▄▁▂▃▅▆▇█"))
	if trimmed == "" {
		return true
	}
	// OpenCode may render the fatal message as a quoted block. After slicing
	// at the signature the closing quote remains on its own decorated line.
	if trimmed == `"` || trimmed == `'` {
		return true
	}
	// OpenCode renders the active mode/model and local provider as structured
	// footer rows. Match that structure rather than any particular model or
	// provider name.
	if openCodeModeModelPattern.MatchString(trimmed) ||
		openCodeLocalSourcePattern.MatchString(trimmed) {
		return true
	}
	// The final row contains an absolute/home-relative workspace path and may
	// include context usage. This covers macOS, Linux, containers, and Windows
	// without treating ordinary assistant/tool prose as footer chrome.
	if openCodeWorkspacePattern.MatchString(trimmed) {
		parts := strings.SplitN(trimmed, " · ", 2)
		if strings.TrimSpace(parts[0]) == "" {
			return false
		}
		return len(parts) == 1 || strings.Contains(strings.ToLower(parts[1]), "context")
	}
	return false
}

func fingerprintModelCrash(signature string) string {
	sum := sha256.Sum256([]byte(signature))
	return "sha256:" + hex.EncodeToString(sum[:])
}
