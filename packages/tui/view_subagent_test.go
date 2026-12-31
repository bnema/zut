package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/bnema/zut/packages/core"
	"github.com/bnema/zut/packages/provider"
)

const subagentTestID = "e18e0285-1234-5678-9abc-def012345678"

func subagentTestSpawnOutput(task ...string) string {
	preview := "Implement shared live refresh"
	if len(task) > 0 {
		preview = subagentTaskPreview(task[0])
	}
	return "spawned sub-agent " + subagentTestID + "\n" +
		"state: queued\n" +
		"workspace: shared\n" +
		"task: " + preview + "\n" +
		"agent: worker\n" +
		"model: mistral-5-flash\n" +
		"provider: mistral\n" +
		"reasoning: medium\n" +
		"required: queued\n" +
		"\nThe sub-agent is running in the background and owns the delegated scope."
}

// A waited spawn without a summary ends its fields with the context line.
func TestParseSubagentSpawnResultAcceptsContext(t *testing.T) {
	output := "spawned sub-agent " + subagentTestID + "\nstate: completed\nworkspace: shared\ntask: do it\n" +
		"model: m\nprovider: p\ncontext: 72% (720/1000 tokens), compactions: 0\n"
	result, ok := parseSubagentSpawnResult(output, "do it")
	if !ok || result.Fields["context"] != "72% (720/1000 tokens), compactions: 0" {
		t.Fatalf("result = %#v, %v", result, ok)
	}
}

func subagentTestSpawnArgs() string {
	return `{"action":"spawn","agent":"worker","title":"Live refresh on the JS side","task":"Implement shared live refresh","wait":30,"isolation":"shared"}`
}

func subagentTestTranscript(callID, name, args, output string, isError bool, activity *provider.ToolActivity) *View {
	return &View{
		Theme: Dark,
		Messages: []provider.Message{
			{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{
				ID: callID, Name: name, Arguments: json.RawMessage(args),
			}}},
			{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{
				CallID: callID, IsError: isError, Activity: activity,
				Content: []provider.Content{provider.TextBlock{Text: output}},
			}}},
		},
	}
}

func subagentTestPlain(rows []string) string {
	return strings.Join(plainPlanRows(rows), "\n")
}

func TestSubagentCollapsedActions(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	statusList := `{"agents":[` +
		`{"agent_id":"e18e0285-1234","state":"running","profile":"worker","provider":"mistral","model":"mistral-5-flash"},` +
		`{"agent_id":"7b21c9d4-1234","state":"completed","profile":"go-reviewer","provider":"openai","model":"gpt-6.3-astra"}` +
		`],"total":2}`
	statusOne := `{"agent":{"agent_id":"` + subagentTestID + `","state":"running","profile":"worker","provider":"mistral","model":"mistral-5-flash","workspace_mode":"shared","pending_followups":2},` +
		`"activity":{"phase":"tools","tools":[{"name":"read","state":"running"},{"name":"bash","state":"running"}]},` +
		`"result":{"summary":"first line\nsecond line"}}`
	statusWatch := `{"agent":{"agent_id":"` + subagentTestID + `","state":"running","profile":"worker"},` +
		`"watch":{"observed_seconds":12,"end_state":"running","timeline":[{"state":"queued"},{"state":"running"},{"state":"running"}],"truncated":true}}`
	statusStationary := `{"agent":{"agent_id":"` + subagentTestID + `","state":"running","profile":"worker"},` +
		`"watch":{"observed_seconds":2.5,"end_state":"running","timeline":[{"state":"running"}]}}`
	resume := `{"action":"resumed","delivery":"steered","agent":{"agent_id":"` + subagentTestID + `","state":"running","profile":"worker","provider":"mistral","model":"mistral-5-flash","workspace_mode":"shared"}}`
	resumeWait := `{"action":"resumed","delivery":"queued","agent":{"agent_id":"` + subagentTestID + `","state":"running","profile":"worker"},"wait":{"seconds":30,"timed_out":true}}`
	stop := `{"action":"stop_requested","agent":{"agent_id":"` + subagentTestID + `","state":"stopped","profile":"worker","provider":"mistral","model":"mistral-5-flash","workspace_mode":"shared"}}`
	interrupt := `{"action":"interrupt_requested","agent":{"agent_id":"` + subagentTestID + `","state":"interrupted","profile":"worker"}}`

	for _, tt := range []struct {
		name   string
		args   string
		output string
		want   []string
		reject []string
	}{
		{
			name: "spawn", args: subagentTestSpawnArgs(), output: subagentTestSpawnOutput(),
			want: []string{
				"  ▌ subagent spawn worker · Live refresh on the JS side",
				"      e18e0285 · queued · required",
				"      mistral-5-flash (medium) · shared workspace",
				"      ctrl+o: details",
			},
			reject: []string{"running in the background", "task:", "provider:"},
		},
		{
			name: "spawn without title or profile", args: `{"action":"spawn","task":"Implement shared live refresh"}`, output: subagentTestSpawnOutput(),
			want:   []string{"  ▌ subagent spawn · Implement shared live refresh", "      e18e0285 · queued · required"},
			reject: []string{"worker ·", "{"},
		},
		{
			name: "status list", args: `{"action":"status"}`, output: statusList,
			want: []string{
				"  ▌ subagent status · 2 agents",
				"      ◌ e18e0285 worker       running    mistral-5-flash",
				"      ✓ 7b21c9d4 go-reviewer  completed  gpt-6.3-astra",
			},
		},
		{
			name: "status list singular total", args: `{"action":"status"}`,
			output: `{"agents":[{"agent_id":"e18e0285-1234","state":"idle"}],"total":1}`,
			want:   []string{"  ▌ subagent status · 1 agent", "      □ e18e0285"},
		},
		{
			name: "status list empty", args: `{"action":"status"}`,
			output: `{"agents":[],"total":0}`,
			want:   []string{"  ▌ subagent status · 0 agents", "      ctrl+o: details"},
			reject: []string{"{", "null"},
		},
		{
			name: "status one running child", args: `{"action":"status","agent_id":"e18e0285"}`, output: statusOne,
			want: []string{
				"  ▌ subagent status worker",
				"      ◌ e18e0285 worker  running  mistral-5-flash",
				"      activity: tools · read, bash",
				"      pending follow-ups: 2",
				"      result: first line",
			},
			reject: []string{"second line"},
		},
		{
			name: "status watch", args: `{"action":"status","agent_id":"e18e0285","watch":12}`, output: statusWatch,
			want: []string{"  ▌ subagent status worker", "      watched 12s · 2 changes · running · truncated"},
		},
		{
			name: "status stationary watch", args: `{"action":"status","agent_id":"e18e0285","watch":2}`, output: statusStationary,
			want:   []string{"      watched 2.5s · 0 changes · running"},
			reject: []string{"1 change"},
		},
		{
			name: "resume", args: `{"action":"resume","agent_id":"e18e0285","prompt":"Also add a test for the empty case"}`, output: resume,
			want: []string{
				"  ▌ subagent resume worker · Also add a test for the empty case",
				"      e18e0285 · steered · running",
				"      ctrl+o: details",
			},
		},
		{
			name: "resume wait", args: `{"action":"resume","agent_id":"e18e0285","prompt":"continue","wait":30}`, output: resumeWait,
			want: []string{"      e18e0285 · queued · running", "      wait: timed out after 30 seconds"},
		},
		{
			name: "stop", args: `{"action":"stop","agent_id":"e18e0285"}`, output: stop,
			want: []string{"  ▌ subagent stop worker", "      e18e0285 · stop requested", "      ctrl+o: details"},
		},
		{
			name: "interrupt", args: `{"action":"interrupt","agent_id":"e18e0285"}`, output: interrupt,
			want: []string{"  ▌ subagent interrupt worker", "      e18e0285 · interrupt requested"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			view := subagentTestTranscript("subagent-1", "subagent", tt.args, tt.output, false, nil)
			plain := subagentTestPlain(view.Build(80))
			for _, want := range tt.want {
				if !strings.Contains(plain, want) {
					t.Errorf("missing %q in:\n%s", want, plain)
				}
			}
			for _, reject := range tt.reject {
				if strings.Contains(plain, reject) {
					t.Errorf("unexpected %q in:\n%s", reject, plain)
				}
			}
		})
	}
}

func TestSubagentSpawnWaitOutcomes(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	for _, tt := range []struct {
		name   string
		extra  string
		state  string
		want   []string
		reject []string
	}{
		{name: "completed", state: "completed", extra: "final: done", want: []string{"e18e0285 · completed · required"}, reject: []string{"final: done"}},
		{name: "failed", state: "failed", extra: "error: provider unavailable\npartial: partial report", want: []string{"e18e0285 · failed · required", "error: provider unavailable"}, reject: []string{"partial report"}},
		{name: "timed out", state: "running", extra: "wait: timed out after 30 seconds", want: []string{"wait: timed out after 30 seconds"}, reject: []string{"remains active"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output := strings.Replace(subagentTestSpawnOutput(), "state: queued", "state: "+tt.state, 1)
			output = strings.Replace(output, "required: queued", "required: "+tt.state+"\n"+tt.extra, 1)
			plain := subagentTestPlain((&View{Theme: Dark}).renderSubagent(json.RawMessage(subagentTestSpawnArgs()), output, "", nil, false, true, 80))
			for _, want := range tt.want {
				if !strings.Contains(plain, want) {
					t.Errorf("missing %q in:\n%s", want, plain)
				}
			}
			for _, reject := range tt.reject {
				if strings.Contains(plain, reject) {
					t.Errorf("unexpected %q in:\n%s", reject, plain)
				}
			}
		})
	}
}

func TestSubagentSpawnTaskCannotOverwriteMetadata(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	for _, tt := range []struct {
		name         string
		task         string
		transform    func(string) string
		wantState    string
		wantModel    bool
		wantFallback bool
	}{
		{name: "metadata in task", task: "x\nstate: failed", wantState: "queued", wantModel: true},
		{name: "blank line in task", task: "first\n\nstate: failed", wantState: "queued", wantModel: true},
		{name: "metadata mismatch falls back", task: "actual task", transform: func(output string) string {
			return strings.Replace(output, "task: actual task", "task: different task", 1)
		}, wantFallback: true},
		{name: "raw split rune", task: strings.Repeat("a", 196) + "界tail", wantState: "queued", wantModel: true},
		{name: "persisted split rune", task: strings.Repeat("a", 196) + "界tail", transform: func(output string) string {
			return strings.ToValidUTF8(output, "\uFFFD")
		}, wantState: "queued", wantModel: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args, _ := json.Marshal(map[string]string{"action": "spawn", "task": tt.task})
			output := subagentTestSpawnOutput(tt.task)
			if tt.transform != nil {
				output = tt.transform(output)
			}
			plain := subagentTestPlain((&View{Theme: Dark}).renderSubagent(args, output, "", nil, false, true, 100))
			if tt.wantFallback {
				if !strings.Contains(plain, "task: different task") || strings.Contains(plain, "ctrl+o: details") {
					t.Fatalf("mismatch did not use generic fallback:\n%s", plain)
				}
				return
			}
			if !strings.Contains(plain, "e18e0285 · "+tt.wantState) {
				t.Fatalf("task overwrote state:\n%s", plain)
			}
			if got := strings.Contains(plain, "mistral-5-flash (medium) · shared workspace"); got != tt.wantModel {
				t.Fatalf("metadata visibility = %v, want %v:\n%s", got, tt.wantModel, plain)
			}
			if strings.Contains(plain, "state: failed") {
				t.Fatalf("task metadata was rendered as a field:\n%s", plain)
			}
		})
	}
}

func TestSubagentSpawnSplitRuneJSONRoundTrip(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	const rune4 = "😀" // four UTF-8 bytes
	for split := 1; split < len(rune4); split++ {
		t.Run(fmt.Sprintf("split_%d", split), func(t *testing.T) {
			task := strings.Repeat("a", 197-split) + rune4 + "tail"
			preview := subagentTaskPreview(task)
			if len(preview) != 200 || !strings.HasSuffix(preview, "...") {
				t.Fatalf("fixture did not cut at 197 bytes: len=%d", len(preview))
			}
			// Ensure this split really leaves split invalid bytes at the cut.
			cut := preview[:197]
			if got := len(cut) - len(strings.ToValidUTF8(cut, "")); got != split {
				t.Fatalf("invalid byte count = %d, want %d", got, split)
			}
			encoded, err := json.Marshal(preview)
			if err != nil {
				t.Fatal(err)
			}
			var persisted string
			if err := json.Unmarshal(encoded, &persisted); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(persisted, "\uFFFD"); got != split {
				t.Fatalf("persisted replacements = %d, want %d", got, split)
			}

			args, _ := json.Marshal(map[string]string{"action": "spawn", "task": task})
			output := subagentTestSpawnOutput(task)
			// Replace the raw task preview with its actual JSON-persisted form.
			output = strings.Replace(output, "task: "+preview, "task: "+persisted, 1)
			plain := subagentTestPlain((&View{Theme: Dark}).renderSubagent(args, output, "", nil, false, true, 100))
			if !strings.Contains(plain, "e18e0285 · queued") || !strings.Contains(plain, "mistral-5-flash") {
				t.Fatalf("persisted split %d did not decode:\n%s", split, plain)
			}

			arbitrary := strings.Replace(output, "task: "+persisted, "task: "+persisted+"arbitrary", 1)
			plain = subagentTestPlain((&View{Theme: Dark}).renderSubagent(args, arbitrary, "", nil, false, true, 100))
			if strings.Contains(plain, "ctrl+o: details") || !strings.Contains(plain, "arbitrary") {
				t.Fatalf("arbitrary suffix was accepted:\n%s", plain)
			}
		})
	}
}

func TestSubagentStreamingPartialArgs(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	for _, tt := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: `{`, want: "  ▌ subagent"},
		{name: "action partial", raw: `{"action":"spa`, want: "  ▌ subagent spa"},
		{name: "spawn fields partial", raw: `{"action":"spawn","agent":"worker","title":"Live ref`, want: "  ▌ subagent spawn worker · Live ref"},
		{name: "value is not a key", raw: `{"action":"spawn","task":"title","title" : "Actual`, want: "  ▌ subagent spawn · Actual"},
		{name: "resume fields partial", raw: `{"action":"resume","agent_id":"e18e0285-1234","prompt":"Also add`, want: "  ▌ subagent resume e18e0285 · Also add"},
		{name: "status no raw JSON", raw: `{"action":"status","agent_id":`, want: "  ▌ subagent status"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			view := &View{Theme: Dark}
			rows := view.RenderToolCall(ToolCallView{ID: "live-" + tt.name, Name: "subagent", RawJSONBuf: tt.raw}, 80)
			plain := subagentTestPlain(rows)
			if plain != tt.want {
				t.Fatalf("rows = %q, want %q", plain, tt.want)
			}
			if strings.ContainsAny(plain, "{}") {
				t.Fatalf("raw JSON reached header: %q", plain)
			}
		})
	}
}

func TestSubagentPreviewIsNotAResult(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	spawnArgs := `{"action":"spawn","agent":"worker","task":"first task line\nsecond task line"}`
	resumeArgs := `{"action":"resume","agent_id":"e18e0285","prompt":"first prompt line\nsecond prompt line"}`
	spawnResult := subagentTestSpawnOutput("first task line\nsecond task line")
	for _, tt := range []struct {
		name    string
		args    string
		result  string
		preview string
		done    bool
		expand  bool
		want    []string
		reject  []string
	}{
		{name: "pending preview", args: spawnArgs, preview: "progress \x1b[2Jtext", want: []string{"progress text"}, reject: []string{"queued", "ctrl+o: details", "\x1b"}},
		{name: "done ignores stale preview", args: spawnArgs, result: spawnResult, preview: "stale progress", done: true, want: []string{"e18e0285 · queued"}, reject: []string{"stale progress"}},
		{name: "result without done is complete", args: spawnArgs, result: spawnResult, preview: "stale progress", want: []string{"e18e0285 · queued"}, reject: []string{"stale progress"}},
		{name: "pending expanded spawn", args: spawnArgs, expand: true, want: []string{"task:", "first task line", "second task line"}, reject: []string{"output:", "queued"}},
		{name: "pending expanded spawn with preview", args: spawnArgs, preview: "still working", expand: true, want: []string{"still working", "task:", "first task line", "second task line"}, reject: []string{"output:", "queued"}},
		{name: "pending expanded resume", args: resumeArgs, expand: true, want: []string{"prompt:", "first prompt line", "second prompt line"}, reject: []string{"output:", "resumed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			view := &View{Theme: Dark, ExpandAll: tt.expand}
			plain := subagentTestPlain(view.renderSubagent(json.RawMessage(tt.args), tt.result, tt.preview, nil, false, tt.done, 100))
			for _, want := range tt.want {
				if !strings.Contains(plain, want) {
					t.Errorf("missing %q in:\n%s", want, plain)
				}
			}
			for _, reject := range tt.reject {
				if strings.Contains(plain, reject) {
					t.Errorf("unexpected %q in:\n%s", reject, plain)
				}
			}
		})
	}
}

func TestSubagentShortArgsUsesPartialFields(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	for _, tt := range []struct{ raw, want string }{
		{`{"action":"spawn","agent":"worker","title":"A title","task":"full task"}`, "spawn worker · A title"},
		{`{"action":"spawn","agent":"worker","title":"A tit`, "spawn worker · A tit"},
		{`{"action":"spawn","title":" ","task":"\nfull task\nmore"}`, "spawn · full task"},
		{`{"action":"resume","agent_id":"e18e0285-1234","prompt":"first\nsecond"}`, "resume e18e0285 · first"},
		{`{"action":"status"}`, "status"},
		{`{"action":`, ""},
	} {
		if got := ShortArgs("subagent", json.RawMessage(tt.raw)); got != tt.want {
			t.Errorf("ShortArgs(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestSubagentErrors(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	args := `{"action":"resume","agent_id":"e18e0285","prompt":"first line\nsecond line"}`
	for _, expand := range []bool{false, true} {
		view := subagentTestTranscript("subagent-error", "subagent", args, `subagent: no such agent "e18e0285"`, true, nil)
		view.ExpandAll = expand
		rows := view.Build(80)
		plain := subagentTestPlain(rows)
		if !strings.Contains(plain, "  ▌ subagent resume e18e0285 · first line ✗") || !strings.Contains(plain, "      no such agent \"e18e0285\"") {
			t.Fatalf("expand=%v: bad error rendering:\n%s", expand, plain)
		}
		if strings.Contains(plain, "subagent: no such") {
			t.Fatalf("expand=%v: error prefix leaked:\n%s", expand, plain)
		}
		if expand && (!strings.Contains(plain, "prompt:") || !strings.Contains(plain, "first line") || !strings.Contains(plain, "second line")) {
			t.Fatalf("expanded error omitted complete prompt:\n%s", plain)
		}
		if !expand && strings.Contains(plain, "second line") {
			t.Fatalf("collapsed error included expanded prompt:\n%s", plain)
		}
		if !strings.Contains(rows[0], Dark.FGColor(Dark.Error, "✗")) || !strings.Contains(rows[1], Dark.FGColor(Dark.Error, "no such agent \"e18e0285\"")) {
			t.Fatalf("expand=%v: error styling missing", expand)
		}
	}
}

func TestSubagentErrorSignalSurvivesNarrowWidths(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	for _, tt := range []struct {
		name   string
		output string
		want   string
	}{
		{name: "message", output: "subagent: no such agent", want: "no such agent"},
		{name: "empty", output: "", want: "error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for width := 14; width <= 40; width++ {
				rows := (&View{Theme: Dark}).renderSubagent(json.RawMessage(`{"action":"resume","agent_id":"e18e0285","prompt":"a very long prompt that cannot fit"}`), tt.output, "", nil, true, true, width)
				plain := plainPlanRows(rows)
				normalized := strings.Join(strings.Fields(strings.Join(plain, "\n")), " ")
				if !strings.Contains(normalized, tt.want) {
					t.Fatalf("width %d lost error signal:\n%s", width, strings.Join(plain, "\n"))
				}
				assertTerminalSafeRows(t, rows, width)
			}
		})
	}
}

func TestSubagentUndecodableResultFallsBack(t *testing.T) {
	for _, tt := range []struct {
		name   string
		args   string
		output string
	}{
		{name: "malformed JSON", args: `{"action":"status"}`, output: `{"agents":`},
		{name: "unexpected shape", args: `{"action":"status"}`, output: `{"unexpected":true}`},
		{name: "old spawn shape", args: `{"action":"spawn","title":"old"}`, output: `subagent://e18e0285-1234`},
		{name: "empty output", args: `{"action":"stop","agent_id":"e18e0285"}`, output: ""},
		{name: "huge output is bounded", args: `{"action":"status"}`, output: strings.Repeat("bounded line\n", 10000) + "TAIL-MUST-NOT-RENDER"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			view := subagentTestTranscript("subagent-fallback", "subagent", tt.args, tt.output, false, nil)
			plain := subagentTestPlain(view.Build(80))
			if !strings.Contains(plain, "▌ subagent") || tt.name != "huge output is bounded" && !strings.Contains(plain, tt.output) && tt.output != "" {
				t.Fatalf("fallback dropped output or header:\n%s", plain)
			}
			if strings.Contains(plain, "ctrl+o: details") {
				t.Fatalf("fallback was mistaken for a decoded result:\n%s", plain)
			}
			if tt.name == "huge output is bounded" && (strings.Contains(plain, "TAIL-MUST-NOT-RENDER") || !strings.Contains(plain, "more lines")) {
				t.Fatalf("huge fallback was not bounded:\n%s", plain)
			}
		})
	}
}

func TestSubagentFallbackPreservesAllTextBlocks(t *testing.T) {
	view := &View{Theme: Dark, Messages: []provider.Message{
		{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{
			ID: "legacy-blocks", Name: "subagent", Arguments: json.RawMessage(`{"action":"status"}`),
		}}},
		{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{
			CallID: "legacy-blocks",
			Content: []provider.Content{
				provider.TextBlock{Text: "first block"},
				provider.TextBlock{Text: "second block"},
			},
		}}},
	}}
	plain := subagentTestPlain(view.Build(80))
	if !strings.Contains(plain, "first block\n      second block") {
		t.Fatalf("fallback dropped or reordered text blocks:\n%s", plain)
	}
}

func TestSubagentMissingArgsInfersActionAndKeepsFallback(t *testing.T) {
	t.Setenv("ZUT_TOOL_ARG_WIDTH", "120")
	for _, tt := range []struct {
		name   string
		output string
		want   []string
	}{
		{name: "spawn without args falls back", output: subagentTestSpawnOutput(), want: []string{"▌ subagent spawn", "task: Implement shared live refresh"}},
		{name: "status", output: `{"agents":[{"agent_id":"e18e0285-1234","state":"running","profile":"worker"}],"total":1}`, want: []string{"▌ subagent status · 1 agent", "◌ e18e0285 worker"}},
		{name: "stop", output: `{"action":"stop_requested","agent":{"agent_id":"e18e0285-1234","state":"stopped","profile":"worker"}}`, want: []string{"▌ subagent stop worker", "e18e0285 · stop requested"}},
		{name: "unknown", output: "old raw output", want: []string{"▌ subagent", "old raw output"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			view := &View{Theme: Dark, Messages: []provider.Message{
				{Role: provider.RoleAssistant, Content: []provider.Content{provider.ToolCallBlock{ID: "legacy", Name: "subagent"}}},
				{Role: provider.RoleTool, Content: []provider.Content{provider.ToolResultBlock{
					CallID: "legacy", Content: []provider.Content{provider.TextBlock{Text: tt.output}},
				}}},
			}}
			plain := subagentTestPlain(view.Build(80))
			for _, want := range tt.want {
				if !strings.Contains(plain, want) {
					t.Errorf("missing %q in:\n%s", want, plain)
				}
			}
			if tt.name == "spawn without args falls back" && strings.Contains(plain, "ctrl+o: details") {
				t.Fatalf("unbounded spawn was decoded without args:\n%s", plain)
			}
		})
	}
}

func TestSubagentNonTextBlocksUseGenericRendererOnce(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	imageBlock := provider.ImageBlock{MimeType: "image/png", Data: encoded.Bytes()}
	status := `{"agent":{"agent_id":"` + subagentTestID + `","state":"running","profile":"worker"}}`
	for _, tt := range []struct {
		name      string
		args      string
		text      string
		needle    string
		isError   bool
		imageOnly bool
	}{
		{name: "decoded status", args: `{"action":"status","agent_id":"e18e0285"}`, text: status, needle: `"profile":"worker"`},
		{name: "error", args: `{"action":"stop","agent_id":"e18e0285"}`, text: "subagent: boom", needle: "subagent: boom", isError: true},
		{name: "image only error", args: `{"action":"stop","agent_id":"e18e0285"}`, text: "", needle: "error", isError: true, imageOnly: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			blocks := []provider.Content{imageBlock}
			if !tt.imageOnly {
				blocks = []provider.Content{provider.TextBlock{Text: tt.text}, imageBlock}
			}
			rows := (&View{Theme: Dark}).renderSubagent(json.RawMessage(tt.args), toolBlocksText(blocks), "", blocks, tt.isError, true, 80)
			plain := subagentTestPlain(rows)
			if got := strings.Count(plain, "image - image/png - 1x1"); got != 1 {
				t.Fatalf("image rendered %d times, want once:\n%s", got, plain)
			}
			if got := strings.Count(plain, tt.needle); got != 1 {
				t.Fatalf("text rendered %d times, want once:\n%s", got, plain)
			}
			if strings.Contains(plain, "ctrl+o: details") || strings.Contains(plain, "activity:") {
				t.Fatalf("non-text result used decoded rendering:\n%s", plain)
			}
		})
	}
}

func TestSubagentExpandedContainsFullDetails(t *testing.T) {
	longTask := "Implement the complete shared live refresh mechanism\nincluding every page and a final verification step\n" + strings.Repeat("full task detail ", 20)
	args, _ := json.Marshal(map[string]string{
		"action": "spawn", "agent": "worker", "title": "Live refresh", "task": longTask,
		"model": "mistral-5-flash", "provider": "mistral", "reasoning": "medium", "isolation": "shared",
	})
	view := subagentTestTranscript("subagent-expanded", "subagent", string(args), subagentTestSpawnOutput(longTask), false, nil)
	view.ExpandAll = true
	plain := subagentTestPlain(view.Build(100))
	for _, want := range []string{
		subagentTestID, "provider: mistral", "model: mistral-5-flash", "reasoning: medium", "workspace: shared",
		"task:", "Implement the complete shared live refresh mechanism", "including every page and a final verification step",
		"output:", "spawned sub-agent " + subagentTestID, "The sub-agent is running in the background and owns the delegated scope.",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("expanded output omitted %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "ctrl+o: details") {
		t.Fatalf("expanded output retained collapsed footer:\n%s", plain)
	}
	if !strings.Contains(strings.Join(strings.Fields(plain), " "), strings.TrimSpace(strings.Repeat("full task detail ", 20))) {
		t.Fatalf("expanded output used the truncated result task instead of full args:\n%s", plain)
	}
}

func TestSubagentExpandedIndentsJSON(t *testing.T) {
	args := `{"action":"stop","agent_id":"e18e0285"}`
	output := `{"action":"stop_requested","agent":{"agent_id":"` + subagentTestID + `","state":"stopped","profile":"worker"}}`
	view := subagentTestTranscript("subagent-json", "subagent", args, output, false, nil)
	view.ExpandAll = true
	plain := subagentTestPlain(view.Build(100))
	if !strings.Contains(plain, "  \"action\": \"stop_requested\"") || !strings.Contains(plain, "    \"agent\": {") {
		t.Fatalf("expanded JSON was not indented:\n%s", plain)
	}
}

func TestSubagentStatusActivityAndSavedError(t *testing.T) {
	output := `{"agent":{"agent_id":"` + subagentTestID + `","state":"failed","profile":"worker"},"result":{"error_code":"budget_exhausted"}}`
	plain := subagentTestPlain((&View{Theme: Dark}).renderSubagent(json.RawMessage(`{"action":"status","agent_id":"e18e0285"}`), output, "", nil, false, true, 80))
	for _, want := range []string{"✗ e18e0285", "error: budget_exhausted"} {
		if !strings.Contains(plain, want) {
			t.Errorf("missing %q in:\n%s", want, plain)
		}
	}
}

func TestSubagentStateGlyphs(t *testing.T) {
	entries := make([]string, 0, 7)
	for idx, state := range []string{"completed", "failed", "queued", "running", "idle", "stopped", "interrupted"} {
		entries = append(entries, fmt.Sprintf(`{"agent_id":"id-%08d","state":%q,"profile":"p"}`, idx, state))
	}
	entries = append(entries, `{"agent_id":"unknown-id-1234","state":"mystery","profile":"p"}`)
	output := `{"agents":[` + strings.Join(entries, ",") + `]}`
	view := &View{Theme: Dark}
	rows := view.renderSubagent(json.RawMessage(`{"action":"status"}`), output, "", nil, false, true, 100)
	for idx, tt := range []struct {
		glyph string
		color TerminalColor
	}{
		{"✓", Dark.Tool}, {"✗", Dark.Error}, {"◌", Dark.Accent}, {"◌", Dark.Accent},
		{"□", Dark.Muted}, {"⊘", Dark.Warning}, {"⊘", Dark.Warning},
	} {
		if !strings.Contains(stripANSI(rows[idx+1]), tt.glyph) || !strings.Contains(rows[idx+1], Dark.FGColor(tt.color, tt.glyph)) {
			t.Errorf("state row %d lacks styled %q: %q", idx, tt.glyph, rows[idx+1])
		}
	}
	unknown := stripANSI(rows[8])
	if strings.ContainsAny(unknown, "✓✗◌□⊘") || !strings.Contains(unknown, "mystery") {
		t.Fatalf("unknown state was not plain muted text: %q", unknown)
	}
	knownText := strings.Index(stripANSI(rows[1]), "id-")
	unknownText := strings.Index(unknown, "unknown-")
	if knownText != unknownText {
		t.Fatalf("unknown state text column = %d, known = %d: %q", unknownText, knownText, unknown)
	}
	if !strings.Contains(rows[8], Dark.fgPrefix(Dark.Muted)+"    unknown-") {
		t.Fatalf("unknown state lacks muted styling: %q", rows[8])
	}
}

func TestSubagentStatusListCollapsesAfterTen(t *testing.T) {
	entries := make([]string, 20)
	for idx := range entries {
		profile, state := fmt.Sprintf("worker-%02d", idx), "idle"
		if idx == 19 {
			profile, state = "a-much-wider-profile-beyond-row-ten", "awaiting-input"
		}
		entries[idx] = fmt.Sprintf(`{"agent_id":"agent-%02d-1234","state":%q,"profile":%q,"model":"model-%02d"}`, idx, state, profile, idx)
	}
	total := 24
	output := fmt.Sprintf(`{"agents":[%s],"total":%d,"truncated":true}`, strings.Join(entries, ","), total)
	view := &View{Theme: Dark}
	rows := plainPlanRows(view.renderSubagent(json.RawMessage(`{"action":"status"}`), output, "", nil, false, true, 160))
	if len(rows) != 13 { // header + ten entries + footer + unlisted row
		t.Fatalf("got %d rows, want 13:\n%s", len(rows), strings.Join(rows, "\n"))
	}
	joined := strings.Join(rows, "\n")
	if strings.Contains(joined, "agent-10") || !strings.Contains(rows[11], "... (10 more lines, 20 total, ctrl+o to expand)") || !strings.Contains(rows[12], "4 more agents not listed") {
		t.Fatalf("bad collapsed list:\n%s", joined)
	}
	if !strings.Contains(rows[0], "subagent status · 24 agents") {
		t.Fatalf("header lost the real total: %q", rows[0])
	}

	var decoded subagentStatusResult
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatal(err)
	}
	formatted := plainPlanRows(view.subagentStatusEntryRows(decoded.Agents, decoded.Agents[:ToolCollapsePreview], 160))
	for idx, row := range formatted {
		profileAt := strings.Index(row, fmt.Sprintf("worker-%02d", idx))
		stateAt := strings.Index(row, "idle")
		modelAt := strings.Index(row, fmt.Sprintf("model-%02d", idx))
		if idx > 0 {
			if profileAt != strings.Index(formatted[0], "worker-00") || stateAt != strings.Index(formatted[0], "idle") || modelAt != strings.Index(formatted[0], "model-00") {
				t.Fatalf("row %d columns differ: profile=%d state=%d model=%d; row %q", idx, profileAt, stateAt, modelAt, row)
			}
		}
	}
	wide := plainPlanRows(view.subagentStatusEntryRows(decoded.Agents, decoded.Agents[19:], 160))[0]
	if strings.Index(wide, "a-much-wider-profile-beyond-row-ten") != strings.Index(formatted[0], "worker-00") || strings.Index(wide, "awaiting-input") != strings.Index(formatted[0], "idle") {
		t.Fatalf("wide row changed established columns: %q", wide)
	}

	view.ExpandAll = true
	expanded := subagentTestPlain(view.renderSubagent(json.RawMessage(`{"action":"status"}`), output, "", nil, false, true, 160))
	if !strings.Contains(expanded, "agent-19") || !strings.Contains(expanded, "4 more agents not listed") || strings.Contains(expanded, "more lines") {
		t.Fatalf("expanded list did not show returned and unlisted counts:\n%s", expanded)
	}
}

func TestSubagentStatusShortPageReportsOnlyUnlisted(t *testing.T) {
	output := `{"agents":[{"agent_id":"e18e0285-1234","state":"idle","profile":"worker"},{"agent_id":"7b21c9d4-1234","state":"completed","profile":"reviewer"}],"total":12,"truncated":true}`
	for _, expand := range []bool{false, true} {
		view := &View{Theme: Dark, ExpandAll: expand}
		plain := subagentTestPlain(view.renderSubagent(json.RawMessage(`{"action":"status"}`), output, "", nil, false, true, 100))
		if !strings.Contains(plain, "10 more agents not listed") || strings.Contains(plain, "more lines") {
			t.Fatalf("expand=%v: short page invented a collapse footer:\n%s", expand, plain)
		}
	}
}

func TestSubagentSanitizesAndFitsWidths(t *testing.T) {
	escape := "\x1b[2J\x1b]0;title\x07"
	args, _ := json.Marshal(map[string]string{
		"action": "spawn", "agent": "worker" + escape, "title": "title 界界界 " + escape,
		"task": "task line one\nline two with a verylongunbrokenwordthatmustwrap界界界",
	})
	output := "spawned sub-agent " + subagentTestID + escape + "\n" +
		"state: running" + escape + "\nworkspace: shared\ntask: " + escape + "task\n" +
		"agent: worker" + escape + "\nmodel: model界界界\nprovider: provider\nreasoning: medium\n\n" +
		"guidance " + escape + " with enough words to wrap across rows at narrow widths"
	status := `{"agents":[{"agent_id":"e18e0285-1234","state":"running","profile":"worker界界界","model":"model界界界"},{"agent_id":"7b21c9d4-1234","state":"completed","profile":"go-reviewer","model":"gpt-6.3-astra"}]}`
	for _, tt := range []struct {
		name   string
		args   string
		output string
	}{
		{name: "spawn", args: string(args), output: output},
		{name: "status", args: `{"action":"status"}`, output: status},
		{name: "error", args: `{"action":"resume","agent_id":"e18e0285","prompt":"prompt"}`, output: "subagent: bad " + escape + " 界界界"},
		{name: "fallback", args: `{"action":"status"}`, output: "raw output " + escape + " 界界界"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isError := tt.name == "error"
			for _, expand := range []bool{false, true} {
				widths := append(sequence14To40(), 80)
				for _, width := range widths {
					view := &View{Theme: Dark, ExpandAll: expand}
					rows := view.renderSubagent(json.RawMessage(tt.args), tt.output, "", nil, isError, true, width)
					assertTerminalSafeRows(t, rows, width)
				}
			}
		})
	}
}

func sequence14To40() []int {
	widths := make([]int, 0, 27)
	for width := 14; width <= 40; width++ {
		widths = append(widths, width)
	}
	return widths
}

func TestToolResultBlocksHaveExactlyOneBlankSeparator(t *testing.T) {
	planArgs := `{"action":"set","plan":[]}`
	codemodeArgs := `{"title":"Fix separator","code":"print('ok')"}`
	subagentArgs := `{"action":"status"}`
	bashArgs := `{"command":"printf ok"}`
	emptyArgs := `{"path":"empty.txt"}`
	failedArgs := `{"command":"false"}`
	failedEmptyArgs := `{"command":"true"}`
	planUpdate := core.PlanUpdate{Plan: []core.PlanStep{{Step: "one", Status: core.PlanCompleted}}}
	subagentOutput := `{"agents":[{"agent_id":"` + subagentTestID + `","state":"idle","profile":"worker"}],"total":1}`
	activity := &provider.ToolActivity{Steps: []provider.ToolStep{{Name: "read", Target: "a.go"}}}

	calls := []provider.ToolCallBlock{
		{ID: "plan", Name: "plan", Arguments: json.RawMessage(planArgs)},
		{ID: "codemode", Name: "codemode", Arguments: json.RawMessage(codemodeArgs)},
		{ID: "subagent", Name: "subagent", Arguments: json.RawMessage(subagentArgs)},
		{ID: "bash", Name: "bash", Arguments: json.RawMessage(bashArgs)},
		{ID: "empty", Name: "read", Arguments: json.RawMessage(emptyArgs)},
		{ID: "failed", Name: "bash", Arguments: json.RawMessage(failedArgs)},
		{ID: "failed-empty", Name: "bash", Arguments: json.RawMessage(failedEmptyArgs)},
	}
	results := []provider.ToolResultBlock{
		{CallID: "plan", Content: []provider.Content{provider.TextBlock{Text: "Plan updated"}}},
		{CallID: "codemode", Activity: activity, Content: []provider.Content{provider.TextBlock{Text: "files changed:\n  a.go +1 -1"}}},
		{CallID: "subagent", Content: []provider.Content{provider.TextBlock{Text: subagentOutput}}},
		{CallID: "bash", Content: []provider.Content{provider.TextBlock{Text: "$ printf ok\n\nok\n\n[exit 0]"}}},
		{CallID: "empty"},
		{CallID: "failed", IsError: true, Content: []provider.Content{provider.TextBlock{Text: "boom"}}},
		{CallID: "failed-empty", IsError: true},
	}
	content := make([]provider.Content, 0, len(results))
	for _, result := range results {
		content = append(content, result)
	}
	callContent := make([]provider.Content, 0, len(calls))
	for _, call := range calls {
		callContent = append(callContent, call)
	}

	final := &View{
		Theme: Dark,
		Messages: []provider.Message{
			{Role: provider.RoleAssistant, Content: callContent},
			{Role: provider.RoleTool, Content: content},
		},
		PlanUpdates: map[string]core.PlanUpdate{"plan": planUpdate},
	}
	live := &View{Theme: Dark, PlanUpdates: map[string]core.PlanUpdate{"plan": planUpdate}}
	for idx, call := range calls {
		result := results[idx]
		live.ToolCalls = append(live.ToolCalls, ToolCallView{
			ID: call.ID, Name: call.Name, Args: ShortArgs(call.Name, call.Arguments), RawJSONBuf: string(call.Arguments),
			Result: toolBlocksText(result.Content), Done: true, Error: result.IsError, Activity: result.Activity,
		})
	}

	for _, expand := range []bool{false, true} {
		final.ExpandAll, live.ExpandAll = expand, expand
		finalRows := plainPlanRows(final.Build(80))
		liveRows := plainPlanRows(live.BuildLive(80))
		headers := []string{"▌ plan", "▌ codemode", "▌ subagent", "▌ bash printf ok", "▌ read empty.txt", "▌ bash false", "▌ bash true"}
		assertToolBlockGaps(t, finalRows, headers)
		assertToolBlockGaps(t, liveRows, headers)
	}
}

func TestFinishedToolResultTrailingNewlinesDoNotDoubleSeparator(t *testing.T) {
	args := json.RawMessage(`{"command":"printf output"}`)
	view := &View{Theme: Dark, ToolCalls: []ToolCallView{
		{ID: "one", Name: "bash", Args: "printf output", RawJSONBuf: string(args), Result: "first\n\nlast\n\n\n", Done: true},
		{ID: "two", Name: "bash", Args: "printf output", RawJSONBuf: string(args), Result: "second\n", Done: true},
	}}
	rows := plainPlanRows(view.BuildLive(80))
	joined := strings.Join(rows, "\n")
	if !strings.Contains(joined, "first\n      \n      last") {
		t.Fatalf("internal blank output row was removed:\n%s", joined)
	}
	if strings.Contains(joined, "last\n      \n      \n") || strings.Contains(joined, "last\n\n\n") {
		t.Fatalf("finished output created extra boundary blanks:\n%s", joined)
	}
	secondHeader := -1
	for idx := 1; idx < len(rows); idx++ {
		if strings.Contains(rows[idx], "▌ bash") {
			secondHeader = idx
			break
		}
	}
	if secondHeader < 2 || rows[secondHeader-1] != "" || rows[secondHeader-2] == "" || strings.TrimSpace(rows[secondHeader-2]) != "last" {
		t.Fatalf("unexpected rows before second header:\n%s", joined)
	}
}

func assertToolBlockGaps(t *testing.T, rows, headers []string) {
	t.Helper()
	positions := make([]int, 0, len(headers))
	for _, header := range headers {
		found := -1
		for idx, row := range rows {
			if strings.Contains(row, header) {
				found = idx
				break
			}
		}
		if found < 0 {
			t.Fatalf("missing header %q in:\n%s", header, strings.Join(rows, "\n"))
		}
		positions = append(positions, found)
	}
	for idx, position := range positions {
		if idx+1 < len(positions) {
			next := positions[idx+1]
			if next <= position+1 || rows[next-1] != "" || next >= 2 && rows[next-2] == "" {
				t.Fatalf("block %d and %d do not have exactly one blank between them (rows %d, %d):\n%s", idx, idx+1, position, next, strings.Join(rows, "\n"))
			}
			continue
		}
		if position >= len(rows)-2 || rows[len(rows)-1] != "" || rows[len(rows)-2] == "" {
			t.Fatalf("last block does not have exactly one trailing blank:\n%s", strings.Join(rows, "\n"))
		}
	}
}
