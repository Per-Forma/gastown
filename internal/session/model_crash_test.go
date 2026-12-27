package session

import "testing"

func TestDetectModelCrashUsesCapturedFatalSignatureOnly(t *testing.T) {
	t.Parallel()

	const fatal = "The model has crashed without additional information. (Exit code: null)"
	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{name: "exact", output: fatal, want: true},
		{name: "surrounding whitespace", output: "\n  " + fatal + "  \n", want: true},
		{name: "ansi and UI decoration", output: "\x1b[31m│ Error: " + fatal + "\x1b[0m", want: true},
		{
			name: "real OpenCode footer remains current fatal",
			output: fatal + `
│ Build · Qwen3.6 35B-A3B (local, loaded)
│ LM Studio (local)
│ ~/gt-setup · 42% context
╰────────────────────────────────────────`,
			want: true,
		},
		{
			name: "Linux OpenCode footer remains current fatal",
			output: fatal + `
│ Build · Llama 3.3 70B Instruct (local, loaded)
│ llama.cpp (local)
│ /home/alice/src/gastown · 18% context
╰────────────────────────────────────────`,
			want: true,
		},
		{
			name: "alternate local model OpenCode footer remains current fatal",
			output: fatal + `
│ Build · DeepSeek R1 14B (local, loaded)
│ Ollama (local)
│ /workspace/gastown · 91% context
╰────────────────────────────────────────`,
			want: true,
		},
		{
			name: "live OpenCode footer with mode glyph and usage columns",
			output: `┃
┃  "` + fatal + `"
┃
     ▣  Build · Qwen3.6 35B-A3B (local, loaded)

  ┃
  ┃
  ┃  Build · Qwen3.6 35B-A3B (local, loaded) LM Studio (local)
  ╹▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀
   /Users/alice/gt/shortener/polecats/nux/ 78.1K (60%) ctrl+p commands`,
			want: true,
		},
		{name: "newer successful progress supersedes fatal", output: fatal + "\nassistant: recovery complete; continuing work", want: false},
		{name: "newer tool progress supersedes footer", output: fatal + "\n│ Build · Qwen3.6 35B-A3B (local, loaded)\nTool: reading AGENTS.md", want: false},
		{name: "footer-like prose is meaningful output", output: fatal + "\nassistant: Build · recovery is complete", want: false},
		{name: "connection refused belongs to infrastructure watchdog", output: "connection refused: LM Studio unavailable", want: false},
		{name: "transport failure belongs to infrastructure watchdog", output: "transport error while sending request", want: false},
		{name: "generic model error is not sufficient", output: "the model crashed", want: false},
		{name: "different exit code is not sufficient", output: "The model has crashed without additional information. (Exit code: 1)", want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fingerprint, got := DetectModelCrash(tt.output)
			if got != tt.want {
				t.Fatalf("DetectModelCrash() matched = %v, want %v", got, tt.want)
			}
			if got && fingerprint != ModelCrashFatalFingerprint {
				t.Fatalf("fingerprint = %q, want %q", fingerprint, ModelCrashFatalFingerprint)
			}
		})
	}
}

func TestDetectModelCrashRecognizesExactLMStudioParserFailure(t *testing.T) {
	t.Parallel()

	const parserFailure = `Engine protocol predict request returned 400: {"error":{"code":400,
"message":"Unable to generate parser for this template. Automatic parser generation failed:
Error: Jinja Exception: System message must be at the beginning.","type":"invalid_request_error"}}`
	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{name: "exact terminal parser failure", output: parserFailure, want: true},
		{
			name: "OpenCode footer remains current parser failure",
			output: parserFailure + `
│ Build · Qwen3.6 27B MLX (local, loaded)
│ LM Studio (local)
│ /Users/alice/gt/mayor · 60% context`,
			want: true,
		},
		{
			name: "terminal hard wraps exact parser signature",
			output: `Engine protocol predict request returned 400: {"error":{"code":400,
┃ "message":"Unable to generate parser for this template. Automatic
┃ parser generation failed: Error: Jinja Exception: System
┃ message must be at the beginning.","type":"invalid_request_error"}}
┃ Build · Qwen3.6 27B MLX (local, loaded)
┃ LM Studio (local)
┃ /Users/alice/gt/mayor`,
			want: true,
		},
		{name: "unrelated HTTP 400", output: `Engine protocol predict request returned 400: invalid request`, want: false},
		{name: "parser error without exact system exception", output: `Engine protocol predict request returned 400: Unable to generate parser for this template. Automatic parser generation failed: unknown filter`, want: false},
		{name: "Jinja exception without protocol 400", output: `Unable to generate parser for this template. Automatic parser generation failed: System message must be at the beginning.`, want: false},
		{name: "stale scrollback followed by progress", output: parserFailure + "\nassistant: continued successfully", want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fingerprint, got := DetectModelCrash(tt.output)
			if got != tt.want {
				t.Fatalf("DetectModelCrash() matched = %v, want %v", got, tt.want)
			}
			if got && fingerprint != ModelParserFatalFingerprint {
				t.Fatalf("fingerprint = %q, want %q", fingerprint, ModelParserFatalFingerprint)
			}
		})
	}
}
