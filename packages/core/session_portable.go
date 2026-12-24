package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bnema/zut/packages/provider"
	"github.com/google/uuid"
)

// PortableExt is the filesystem extension used for exported sessions.
// A ".zutsession" is just a zut JSONL session file with the meta
// header rewritten so the importing user gets fresh ownership.
const PortableExt = ".zutsession"

// sessionPrefilterBufferSize bounds how much of a skipped row is held at once
// while searching transcripts for a daemon ID.
const sessionPrefilterBufferSize = 32 * 1024

// ExportSession writes the session at srcPath to dstPath as a
// portable .zutsession file. If dstPath is an existing directory the
// file is created inside it with a name derived from the session's
// meta ("YYYYMMDD-HHMMSS-<first-prompt-excerpt>.zutsession"). The
// destination's directory is created if needed. Returns the final
// resolved path so the caller can tell the user where it landed.
//
// The on-disk format is unchanged from a live session; only the
// meta.cwd is stripped of its per-machine prefix (the importing
// user doesn't care what directory it came from). Everything else
// round-trips byte-for-byte.
func ExportSession(srcPath, dstPath string) (string, error) {
	if srcPath == "" {
		return "", errors.New("export: source path is empty")
	}
	if dstPath == "" {
		return "", errors.New("export: destination path is empty")
	}

	// Read the effective snapshot so a later model/provider update is not
	// replaced by the stale metadata in the first row.
	snapshot, err := ReadSessionSnapshot(srcPath)
	if err != nil {
		return "", fmt.Errorf("export: read session snapshot: %w", err)
	}

	// Read the source meta up-front so we can name the output sensibly
	// when dstPath is a directory, and so we can validate it's a real
	// session before starting to write.
	src, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("export: open source: %w", err)
	}
	defer src.Close()

	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 64*1024), 20*1024*1024)
	if !sc.Scan() {
		return "", errors.New("export: session file is empty")
	}
	var head sessionLine
	if err := json.Unmarshal(sc.Bytes(), &head); err != nil {
		return "", fmt.Errorf("export: parse meta: %w", err)
	}
	if head.Type != "meta" || head.Meta == nil {
		return "", errors.New("export: first line is not a meta row")
	}

	// Scan the rest of the file for the first user message so we can
	// build a humane filename. Only reads if dstPath doesn't already
	// end in .zutsession.
	firstPrompt := ""
	if !strings.HasSuffix(strings.ToLower(dstPath), PortableExt) {
		if fi, _ := os.Stat(dstPath); fi == nil || fi.IsDir() {
			p, err := firstUserPrompt(src)
			if err != nil {
				return "", fmt.Errorf("export: read first prompt: %w", err)
			}
			firstPrompt = p
		}
	}

	// Resolve dstPath: if it's a directory, build a name inside it.
	outPath := dstPath
	if fi, err := os.Stat(dstPath); err == nil && fi.IsDir() {
		name := filenameFor(head.Meta.Started, head.Meta.ID, firstPrompt)
		outPath = filepath.Join(dstPath, name)
	} else if !strings.HasSuffix(strings.ToLower(outPath), PortableExt) {
		outPath += PortableExt
	}

	// Re-open the source from the top since we advanced the scanner.
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("export: rewind: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return "", fmt.Errorf("export: mkdir dst: %w", err)
	}
	dst, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", fmt.Errorf("export: create dst: %w", err)
	}
	defer dst.Close()
	bw := bufio.NewWriter(dst)

	// Rewrite the meta row: strip the cwd (the importing user has
	// their own) and keep everything else identical. ID stays so the
	// export is traceable; the importer will rotate to a fresh ID.
	exportMeta := snapshot.Meta
	exportMeta.CWD = ""
	metaLine, err := json.Marshal(sessionLine{Type: "meta", Meta: &exportMeta})
	if err != nil {
		return "", fmt.Errorf("export: marshal meta: %w", err)
	}
	if _, err := bw.Write(metaLine); err != nil {
		return "", err
	}
	if err := bw.WriteByte('\n'); err != nil {
		return "", err
	}

	// Stream every non-meta row verbatim, except for shared blocks: they can
	// name unrelated projects and sessions. Use ReadBytes instead of
	// bufio.Scanner: large sessions can contain very long JSONL rows
	// (image blocks, big tool outputs, compacted history) that exceed
	// Scanner's token limit and fail with "token too long".
	r := bufio.NewReader(src)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimRight(line, "\r\n")
			var h sessionLineHead
			if err := json.Unmarshal(line, &h); err == nil && h.Type != "meta" {
				line, keep, serr := withoutSharedRows(h.Type, line)
				if serr != nil {
					return "", fmt.Errorf("export: drop shared context: %w", serr)
				}
				if keep {
					if _, werr := bw.Write(line); werr != nil {
						return "", werr
					}
					if werr := bw.WriteByte('\n'); werr != nil {
						return "", werr
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("export: read source: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		return "", err
	}
	return outPath, nil
}

// withoutSharedRows removes shared blocks from a transcript row. It reports
// false for a message row that is one, and rewrites a compaction row that
// holds some; any other row is returned as it is.
func withoutSharedRows(typeName string, line []byte) ([]byte, bool, error) {
	shared := func(raw json.RawMessage) bool {
		var head struct {
			Role provider.Role     `json:"role"`
			Meta map[string]string `json:"meta"`
		}
		return json.Unmarshal(raw, &head) == nil && isSharedContextMessage(provider.Message{Role: head.Role, Meta: head.Meta})
	}
	if typeName != "message" && typeName != "compaction" {
		return line, true, nil
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal(line, &row); err != nil {
		return nil, false, err
	}
	if typeName == "message" {
		return line, !shared(row["message"]), nil
	}
	var messages []json.RawMessage
	if raw, ok := row["messages"]; ok {
		if err := json.Unmarshal(raw, &messages); err != nil {
			return nil, false, err
		}
	}
	kept := slices.DeleteFunc(slices.Clone(messages), shared)
	if len(kept) == len(messages) {
		return line, true, nil
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, false, err
	}
	row["messages"] = encoded
	// Archive readers know a compaction row by its leading type, which
	// marshalling a map would sort behind other keys.
	delete(row, "type")
	rest, err := json.Marshal(row)
	if err != nil {
		return nil, false, err
	}
	return append([]byte(`{"type":"compaction",`), rest[1:]...), true, nil
}

// ImportSession copies the .zutsession file at srcPath into the
// running user's session store under the given root+cwd, rewriting
// the meta's id / cwd / started fields so the imported session is
// owned by the current user / directory / clock. Returns the path
// of the created session file, ready to pass to OpenSession.
//
// The imported session is a first-class zut session: it'll show up
// in the Finder, /fork, and on-disk summaries just like any other.
// Messages and usage rows are preserved verbatim.
func ImportSession(srcPath, root, cwd, version string) (string, error) {
	if srcPath == "" {
		return "", errors.New("import: source path is empty")
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("import: open source: %w", err)
	}
	defer src.Close()

	// Read the effective metadata before committing to a destination. Meta
	// rows are append-only, so the first row may describe an older provider or
	// model after a runtime switch.
	snapshot, err := ReadSessionSnapshot(srcPath)
	if err != nil {
		return "", fmt.Errorf("import: read session snapshot: %w", err)
	}

	// Validate the file header before committing to a destination.
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 64*1024), 20*1024*1024)
	if !sc.Scan() {
		return "", errors.New("import: session file is empty")
	}
	var head sessionLine
	if err := json.Unmarshal(sc.Bytes(), &head); err != nil {
		return "", fmt.Errorf("import: parse meta: %w", err)
	}
	if head.Type != "meta" || head.Meta == nil {
		return "", errors.New("import: first line is not a meta row")
	}

	// Build the destination inside the current cwd's session dir
	// with a fresh timestamped name.
	dir := SessionsDir(root, cwd)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	newID := uuid.NewString()
	name := fmt.Sprintf("%s-%s.jsonl", time.Now().UTC().Format("20060102-150405"), newID[:8])
	outPath := filepath.Join(dir, name)
	dst, err := os.OpenFile(outPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", fmt.Errorf("import: create dst: %w", err)
	}
	defer dst.Close()
	bw := bufio.NewWriter(dst)

	// Write a fresh meta row claiming ownership.
	now := time.Now()
	timezone, timezoneOffset := localTimeMetadata(now)
	importMeta := SessionMeta{
		ID:             newID,
		CWD:            cwd,
		Model:          snapshot.Meta.Model,
		Provider:       snapshot.Meta.Provider,
		Started:        now.UTC(),
		Version:        version,
		Title:          snapshot.Title,
		Timezone:       timezone,
		TimezoneOffset: timezoneOffset,
		CompactHandoff: append(json.RawMessage(nil), snapshot.Meta.CompactHandoff...),
		Mission:        cloneSessionMission(snapshot.Meta.Mission),
		Goal:           cloneSessionGoal(snapshot.Meta.Goal),
		GoalHistory:    cloneGoalHistory(snapshot.Meta.GoalHistory),
		Plan:           cloneSessionPlan(snapshot.Meta.Plan),
		Rules:          cloneSessionRules(snapshot.Meta.Rules),
		Skills:         cloneRetainedSkills(snapshot.Meta.Skills),
	}
	metaLine, err := json.Marshal(sessionLine{Type: "meta", Meta: &importMeta})
	if err != nil {
		return "", fmt.Errorf("import: marshal meta: %w", err)
	}
	if _, err := bw.Write(metaLine); err != nil {
		return "", err
	}
	if err := bw.WriteByte('\n'); err != nil {
		return "", err
	}

	// Rewind the source and stream every non-meta row. Avoid
	// bufio.Scanner so exported sessions with huge JSONL rows import
	// cleanly.
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("import: rewind: %w", err)
	}
	if err := forEachJSONLLine(src, func(line []byte) error {
		var h sessionLineHead
		if err := json.Unmarshal(line, &h); err != nil || h.Type == "meta" {
			return nil
		}
		if _, err := bw.Write(line); err != nil {
			return err
		}
		return bw.WriteByte('\n')
	}); err != nil {
		return "", fmt.Errorf("import: read source: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return "", err
	}
	return outPath, nil
}

// BranchSession creates a new session in root/cwd that contains the
// parent's messages 0..upToMessageIdx-1 (i.e. the first N user+
// assistant+tool rows). The new meta records Parent=<parent id> and
// ForkPoint=N so /session tree can rebuild the branch topology
// later. The effective repaired prefix is materialized, and all eligible
// usage checkpoints at or before the cut are preserved so the running cost
// tracker can reconstruct the final-turn delta. A boundary that ends on a
// tool call is extended through its paired tool result.
//
// upToMessageIdx is a count over the flat message stream as
// returned by OpenSession. To "branch at user turn 3" the caller
// passes the index of that user message in msgs + 1 (so the
// message itself is included). The caller figures that out; this
// helper rejects a count outside the current effective snapshot.
//
// Returns the path of the new session file, ready for OpenSession.
func BranchSession(parentPath, root, cwd, version string, upToMessageIdx int) (string, error) {
	return branchSession(context.Background(), parentPath, root, cwd, version, upToMessageIdx, false)
}

// BranchSessionHidden creates a branch that participates in /session tree and
// /find but is omitted from flat session lists. Used for in-place tree navigation.
func BranchSessionHidden(parentPath, root, cwd, version string, upToMessageIdx int) (string, error) {
	return branchSession(context.Background(), parentPath, root, cwd, version, upToMessageIdx, true)
}

func branchSession(ctx context.Context, parentPath, root, cwd, version string, upToMessageIdx int, hideFromSessions bool) (string, error) {
	if parentPath == "" {
		return "", errors.New("branch: parent path is empty")
	}
	if upToMessageIdx < 0 {
		return "", errors.New("branch: upToMessageIdx must be >= 0")
	}

	snapshot, err := readSessionSnapshot(ctx, parentPath)
	if err != nil {
		return "", fmt.Errorf("branch: read parent snapshot: %w", err)
	}
	if upToMessageIdx > len(snapshot.Messages) {
		return "", fmt.Errorf("branch: upToMessageIdx %d exceeds effective message count %d", upToMessageIdx, len(snapshot.Messages))
	}

	// A tool-call row is not a safe provider boundary by itself. Accept the
	// convenient row index used by existing callers, but extend it through the
	// immediately paired tool result when necessary. Orphan calls already have
	// a synthetic result in the shared snapshot.
	limit := upToMessageIdx
	if limit > 0 && limit < len(snapshot.Messages) && messageHasToolCalls(snapshot.Messages[limit-1]) && snapshot.Messages[limit].Role == provider.RoleTool {
		limit++
	}

	extensionState, err := readExtensionStateAtFork(ctx, parentPath, limit)
	if err != nil {
		return "", err
	}
	compactHandoff := compactHandoffAtBranch(snapshot.Meta, snapshot.Messages, limit)
	goal := goalAtBranch(snapshot.Meta, snapshot.Messages, limit)
	return writeBranchSession(root, cwd, version, snapshot.Meta, snapshot.Messages, snapshot.UsageCheckpoints, limit, hideFromSessions, false, dropsSharedContext(ctx), extensionState, compactHandoff, goal)
}

// ForkSessionToCWD copies the full effective transcript of a non-live session
// into a new visible session owned by cwd. The parent file is only read; the
// new session records the parent ID and starts from the parent's latest
// extension state, compaction handoff, goal, and plan.
func ForkSessionToCWD(ctx context.Context, parentPath, root, cwd, version string) (string, error) {
	if parentPath == "" {
		return "", errors.New("fork: parent path is empty")
	}
	if cwd == "" || !filepath.IsAbs(cwd) {
		return "", fmt.Errorf("fork: cwd %q must be an absolute path", cwd)
	}
	snapshot, err := readSessionSnapshot(ctx, parentPath)
	if err != nil {
		return "", fmt.Errorf("fork: read parent snapshot: %w", err)
	}
	if err := contextErr(ctx); err != nil {
		return "", err
	}
	limit := len(snapshot.Messages)
	compactHandoff := compactHandoffAtBranch(snapshot.Meta, snapshot.Messages, limit)
	goal := goalAtBranch(snapshot.Meta, snapshot.Messages, limit)
	return writeBranchSession(root, cwd, version, snapshot.Meta, snapshot.Messages, snapshot.UsageCheckpoints, limit, false, false, false, snapshot.ExtensionState, compactHandoff, goal)
}

// BranchSessionHiddenFromHistory creates a hidden tree branch from a
// pre-compaction transcript segment. The segment is already repaired and is
// kept separate from the effective snapshot so normal resume semantics remain
// unchanged while older fork points stay usable.
func BranchSessionHiddenFromHistory(parentPath, root, cwd, version string, segment SessionHistorySegment, upToMessageIdx int) (string, error) {
	return branchSessionHiddenFromHistory(context.Background(), parentPath, root, cwd, version, segment, upToMessageIdx)
}

func branchSessionHiddenFromHistory(ctx context.Context, parentPath, root, cwd, version string, segment SessionHistorySegment, upToMessageIdx int) (string, error) {
	if parentPath == "" {
		return "", errors.New("branch: parent path is empty")
	}
	if upToMessageIdx < 0 {
		return "", errors.New("branch: upToMessageIdx must be >= 0")
	}
	if upToMessageIdx > len(segment.Messages) {
		return "", fmt.Errorf("branch: upToMessageIdx %d exceeds historical message count %d", upToMessageIdx, len(segment.Messages))
	}

	snapshot, err := readSessionSnapshot(ctx, parentPath)
	if err != nil {
		return "", fmt.Errorf("branch: read parent snapshot: %w", err)
	}
	limit := upToMessageIdx
	if limit > 0 && limit < len(segment.Messages) && messageHasToolCalls(segment.Messages[limit-1]) && segment.Messages[limit].Role == provider.RoleTool {
		limit++
	}
	extensionState, err := readExtensionStateAtFork(ctx, parentPath, limit)
	if err != nil {
		return "", err
	}
	return writeBranchSession(root, cwd, version, snapshot.Meta, segment.Messages, segment.UsageCheckpoints, limit, true, true, dropsSharedContext(ctx), extensionState, nil, nil)
}

// readExtensionStateAtFork reconstructs the latest extension snapshot that was
// persisted at or before a branch boundary. Extension state is independent of
// provider messages, but its timeline still follows the effective message
// stream across compaction rows.
func readExtensionStateAtFork(ctx context.Context, path string, limit int) (map[string]json.RawMessage, error) {
	f, err := openForkParent(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("branch: open parent for extension state: %w", err)
	}
	defer f.Close()

	state := make(map[string]json.RawMessage)
	forkState := make(map[string]json.RawMessage)
	cloneState := func(source map[string]json.RawMessage) map[string]json.RawMessage {
		clone := make(map[string]json.RawMessage, len(source))
		for name, raw := range source {
			clone[name] = append(json.RawMessage(nil), raw...)
		}
		return clone
	}
	applyState := func(target map[string]json.RawMessage, row sessionLogRow) {
		if len(row.state) == 0 || strings.TrimSpace(string(row.state)) == "null" {
			delete(target, row.extension)
			return
		}
		if json.Valid(row.state) {
			target[row.extension] = append(json.RawMessage(nil), row.state...)
		}
	}
	effectiveCount := 0
	err = forEachSessionLogRowContext(ctx, f, func(row sessionLogRow) error {
		switch row.typeName {
		case "message":
			effectiveCount++
		case "compaction":
			effectiveCount = len(row.messages)
			// A compaction replaces the effective transcript. State that was
			// recorded anywhere before this boundary belongs to every fork
			// inside the replacement transcript, even when its old message
			// index was after the requested fork point.
			forkState = cloneState(state)
		case "extension_state":
			if row.extension == "" || len(row.state) > maxExtensionStateBytes {
				return nil
			}
			applyState(state, row)
			if effectiveCount <= limit {
				applyState(forkState, row)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("branch: read extension state: %w", err)
	}
	return forkState, nil
}

func compactHandoffAtBranch(parent SessionMeta, messages []provider.Message, limit int) json.RawMessage {
	if len(parent.CompactHandoff) == 0 || limit != len(messages) {
		return nil
	}
	return append(json.RawMessage(nil), parent.CompactHandoff...)
}

func goalAtBranch(parent SessionMeta, messages []provider.Message, limit int) *SessionGoal {
	if limit != len(messages) {
		return nil
	}
	return cloneSessionGoal(parent.Goal)
}

func missionAtBranch(parent SessionMeta, messages []provider.Message, limit int) *SessionMission {
	if limit != len(messages) {
		return nil
	}
	return cloneSessionMission(parent.Mission)
}

func cloneSessionGoal(goal *SessionGoal) *SessionGoal {
	if goal == nil {
		return nil
	}
	clone := *goal
	if goal.TokenBudget != nil {
		budget := *goal.TokenBudget
		clone.TokenBudget = &budget
	}
	return &clone
}

func cloneGoalHistory(history []SessionGoal) []SessionGoal {
	if len(history) == 0 {
		return nil
	}
	clone := make([]SessionGoal, len(history))
	for index := range history {
		clone[index] = *cloneSessionGoal(&history[index])
	}
	return clone
}

func goalHistoryAtBranch(parent SessionMeta, messages []provider.Message, limit int) []SessionGoal {
	if limit != len(messages) {
		return nil
	}
	return cloneGoalHistory(parent.GoalHistory)
}

// cloneSessionPlan returns an independent copy of plan, or nil.
func cloneSessionPlan(plan *SessionPlan) *SessionPlan {
	if plan == nil {
		return nil
	}
	clone := *plan
	clone.Steps = clonePlanSteps(plan.Steps)
	return &clone
}

// planAtBranch reconstructs the agent-owned plan as it stood at a fork point.
//
// A fork at the end of the effective transcript keeps the parent's persisted
// plan: it is what the host recorded, and it is the only surviving record when
// the parent was compacted and its plan calls are gone.
//
// A fork that cuts the transcript short replays the plan calls inside that prefix
// and reaches back no further, so the branch never inherits work its own
// transcript does not contain — the rule goals already follow. Replay skips calls
// whose paired tool result failed, was denied, or is missing: those calls left a
// transcript row but changed nothing.
func planAtBranch(parent SessionMeta, messages []provider.Message, limit int) *SessionPlan {
	if limit > len(messages) {
		limit = len(messages)
	}
	if limit == len(messages) {
		return cloneSessionPlan(parent.Plan)
	}
	steps, _ := replayPlanOps(messages[:limit])
	if len(steps) == 0 {
		return nil
	}
	// Normalize the replay result so a hand-edited or legacy transcript cannot
	// seed a branch with steps the live agent could never hold.
	return normalizeSessionPlan(&SessionPlan{Steps: steps})
}

// PlanUpdateSnapshots reconstructs the per-call checklist snapshots the host
// renders from a transcript. The transcript stores only per-call deltas, so the
// materialized list shown for a historical plan call cannot be read back from
// its arguments; it must be rebuilt by applying each accepted operation in
// order. The result is keyed by tool-call id. Both the legacy update_plan
// full-list shape and the plan action shape are accepted, and calls whose paired
// tool result failed, was denied, or is missing are skipped, matching
// planAtBranch.
func PlanUpdateSnapshots(messages []provider.Message) map[string]PlanUpdate {
	_, snapshots := replayPlanOps(messages)
	return snapshots
}

// replayPlanOps applies every successful plan call in segment in order and
// returns the final steps plus the materialized checklist after each applied
// call, keyed by tool-call id. Read-only or invalid operations do not change
// state and therefore produce no snapshot.
func replayPlanOps(segment []provider.Message) ([]PlanStep, map[string]PlanUpdate) {
	applied := planToolResults(segment)
	var steps []PlanStep
	var snapshots map[string]PlanUpdate
	for idx := range segment {
		for _, content := range segment[idx].Content {
			call, ok := content.(provider.ToolCallBlock)
			if !ok || !applied[call.ID] {
				continue
			}
			op, ok := planOperationFromToolCall(call.Name, call.Arguments)
			if !ok {
				continue
			}
			next, touched, ok := applyPlanOperation(steps, op)
			if !ok {
				continue
			}
			steps = next
			if snapshots == nil {
				snapshots = make(map[string]PlanUpdate)
			}
			snapshots[call.ID] = PlanUpdate{Explanation: op.Explanation, Plan: clonePlanSteps(steps), Changed: touched}
		}
	}
	return steps, snapshots
}

// planToolResults maps the call ids in segment to whether their tool result
// reports success. A call whose result is an error, or that has no result at all
// because the turn ended first, never changed the plan.
func planToolResults(segment []provider.Message) map[string]bool {
	applied := make(map[string]bool)
	for idx := range segment {
		for _, content := range segment[idx].Content {
			result, ok := content.(provider.ToolResultBlock)
			if !ok || result.CallID == "" {
				continue
			}
			applied[result.CallID] = !result.IsError
		}
	}
	return applied
}

const (
	// planToolName is the current plan tool name. Core cannot import
	// packages/agent/tools, so the wire name is repeated here for transcript
	// replay.
	planToolName = "plan"
	// legacyPlanToolName is the pre-rename checklist tool. Historical sessions
	// still carry its calls.
	legacyPlanToolName = "update_plan"
)

type planToolStep struct {
	Step   *string `json:"step"`
	Status *string `json:"status"`
}

type planToolStepUpdate struct {
	Index  int     `json:"index"`
	Status string  `json:"status"`
	Step   *string `json:"step"`
}

// planOperationFromToolCall decodes one plan-affecting tool call. The legacy
// update_plan shape carries a full list with replace semantics, so it maps to a
// set operation; the new shape carries an explicit action.
func planOperationFromToolCall(name string, args json.RawMessage) (PlanOperation, bool) {
	switch name {
	case legacyPlanToolName:
		var legacy struct {
			Explanation *string         `json:"explanation"`
			Plan        *[]planToolStep `json:"plan"`
		}
		if err := json.Unmarshal(args, &legacy); err != nil || legacy.Plan == nil {
			return PlanOperation{}, false
		}
		steps, ok := planToolSteps(*legacy.Plan)
		if !ok {
			return PlanOperation{}, false
		}
		return PlanOperation{Action: "set", Explanation: legacy.Explanation, Steps: steps}, true
	case planToolName:
		var raw struct {
			Action      string               `json:"action"`
			Explanation *string              `json:"explanation"`
			Steps       []planToolStep       `json:"steps"`
			Updates     []planToolStepUpdate `json:"updates"`
			Index       int                  `json:"index"`
			Status      string               `json:"status"`
			Step        *string              `json:"step"`
		}
		if err := json.Unmarshal(args, &raw); err != nil {
			return PlanOperation{}, false
		}
		steps, ok := planToolSteps(raw.Steps)
		if !ok {
			return PlanOperation{}, false
		}
		op := PlanOperation{
			Action:      raw.Action,
			Explanation: raw.Explanation,
			Steps:       steps,
			Index:       raw.Index,
		}
		if raw.Action == "update" {
			for _, update := range raw.Updates {
				op.Updates = append(op.Updates, PlanStepUpdate{Index: update.Index, Text: update.Step, Status: PlanStepStatus(update.Status)})
			}
			// Sessions written before bulk updates carry one top-level
			// index/status/step edit. Replay it as a one-entry update.
			if len(raw.Updates) == 0 && raw.Index != 0 {
				op.Updates = []PlanStepUpdate{{Index: raw.Index, Text: raw.Step, Status: PlanStepStatus(raw.Status)}}
			}
		}
		return op, true
	default:
		return PlanOperation{}, false
	}
}

func planToolSteps(raw []planToolStep) ([]PlanStep, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	steps := make([]PlanStep, 0, len(raw))
	for _, step := range raw {
		if step.Step == nil {
			return nil, false
		}
		steps = append(steps, PlanStep{Step: *step.Step, Status: planToolStatus(step.Status)})
	}
	return steps, true
}

// planToolStatus defaults an omitted status to pending, matching the schema's
// optional status on new-shape steps.
func planToolStatus(status *string) PlanStepStatus {
	if status == nil {
		return PlanPending
	}
	return PlanStepStatus(*status)
}

// applyPlanOperation replays op against steps. It returns the new steps, the
// 0-based indices an add or update touched, and whether state changed. Invalid
// or read-only operations leave steps untouched.
func applyPlanOperation(steps []PlanStep, op PlanOperation) ([]PlanStep, []int, bool) {
	switch op.Action {
	case "set":
		return clonePlanSteps(op.Steps), nil, true
	case "add":
		if len(op.Steps) == 0 {
			return steps, nil, false
		}
		return append(clonePlanSteps(steps), clonePlanSteps(op.Steps)...), appendedPlanIndices(len(steps), len(op.Steps)), true
	case "update":
		next, touched, err := applyPlanStepUpdates(steps, op.Updates)
		if err != nil {
			return steps, nil, false
		}
		return next, touched, true
	case "remove":
		if op.Index < 1 || op.Index > len(steps) {
			return steps, nil, false
		}
		return append(steps[:op.Index-1:op.Index-1], steps[op.Index:]...), nil, true
	case "clear":
		return nil, nil, true
	default:
		return steps, nil, false
	}
}

// historical marks messages as an older pre-compaction segment rather than the
// effective transcript, so parent state newer than that segment is not copied.
func writeBranchSession(root, cwd, version string, parent SessionMeta, messages []provider.Message, checkpoints []SessionUsageCheckpoint, limit int, hideFromSessions, historical, dropShared bool, extensionState map[string]json.RawMessage, compactHandoff json.RawMessage, goal *SessionGoal) (string, error) {
	dir := SessionsDir(root, cwd)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	newID := uuid.NewString()
	now := time.Now()
	timezone, timezoneOffset := localTimeMetadata(now)
	name := fmt.Sprintf("%s-%s.jsonl", now.UTC().Format("20060102-150405"), newID[:8])
	outPath := filepath.Join(dir, name)
	// Build in a same-directory temporary file. Rename is atomic only when
	// the temporary and final paths share a directory; closing the file first
	// also ensures no buffered writer or descriptor can expose a partial branch.
	dst, err := os.CreateTemp(dir, ".zut-branch-*.tmp")
	if err != nil {
		return "", fmt.Errorf("branch: create temp: %w", err)
	}
	tmpPath := dst.Name()
	if err := dst.Chmod(0o644); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("branch: chmod temp: %w", err)
	}
	committed := false
	defer func() {
		_ = dst.Close()
		if !committed {
			_ = os.Remove(tmpPath)
			_ = os.Remove(outPath)
		}
	}()
	bw := bufio.NewWriter(dst)

	// keptBefore is how many of the first n messages the branch copies.
	keptBefore := func(n int) int {
		if !dropShared {
			return n
		}
		kept := 0
		for _, msg := range messages[:n] {
			if !isSharedContextMessage(msg) {
				kept++
			}
		}
		return kept
	}

	branchMeta := SessionMeta{
		ID:               newID,
		CWD:              cwd,
		Model:            parent.Model,
		Provider:         parent.Provider,
		Started:          now.UTC(),
		Version:          version,
		Timezone:         timezone,
		TimezoneOffset:   timezoneOffset,
		Parent:           parent.ID,
		ForkPoint:        keptBefore(limit),
		HideFromSessions: hideFromSessions,
		CompactHandoff:   append(json.RawMessage(nil), compactHandoff...),
		Mission:          missionAtBranch(parent, messages, limit),
		Goal:             cloneSessionGoal(goal),
		GoalHistory:      goalHistoryAtBranch(parent, messages, limit),
		Plan:             planAtBranch(parent, messages, limit),
		Rules:            rulesAtBranch(parent, messages, limit, historical),
		Skills:           skillsAtBranch(parent, messages, limit, historical),
	}
	metaLine, err := json.Marshal(sessionLine{Type: "meta", Meta: &branchMeta})
	if err != nil {
		return "", fmt.Errorf("branch: marshal meta: %w", err)
	}
	if _, err := bw.Write(metaLine); err != nil {
		return "", err
	}
	if err := bw.WriteByte('\n'); err != nil {
		return "", err
	}

	for idx := 0; idx < limit; idx++ {
		msg := messages[idx]
		if dropShared && isSharedContextMessage(msg) {
			continue
		}
		line, err := json.Marshal(sessionLine{Type: "message", Message: &msg})
		if err != nil {
			return "", fmt.Errorf("branch: marshal message %d: %w", idx, err)
		}
		if _, err := bw.Write(line); err != nil {
			return "", err
		}
		if err := bw.WriteByte('\n'); err != nil {
			return "", err
		}
	}

	// Extension snapshots are branch state, not provider-visible transcript
	// content. Write the latest snapshot that existed at the fork point so a
	// child branch starts from the same extension state as its copied prefix.
	extensionNames := make([]string, 0, len(extensionState))
	for name := range extensionState {
		extensionNames = append(extensionNames, name)
	}
	sort.Strings(extensionNames)
	for _, name := range extensionNames {
		line, err := json.Marshal(sessionLine{Type: "extension_state", Extension: name, State: extensionState[name]})
		if err != nil {
			return "", fmt.Errorf("branch: marshal extension state: %w", err)
		}
		if _, err := bw.Write(line); err != nil {
			return "", fmt.Errorf("branch: write extension state: %w", err)
		}
		if err := bw.WriteByte('\n'); err != nil {
			return "", fmt.Errorf("branch: terminate extension state row: %w", err)
		}
	}
	// Preserve every cumulative checkpoint that belongs to this prefix. The
	// final two rows are needed to reconstruct LastTurnUsage as a delta.
	for _, checkpoint := range checkpoints {
		if checkpoint.MessageCount > limit {
			continue
		}
		usageLine, err := json.Marshal(sessionLine{
			Type:       "usage",
			Usage:      &checkpoint.Cumulative,
			Cumulative: &checkpoint.Cumulative,
		})
		if err != nil {
			return "", fmt.Errorf("branch: marshal usage: %w", err)
		}
		if _, err := bw.Write(usageLine); err != nil {
			return "", err
		}
		if err := bw.WriteByte('\n'); err != nil {
			return "", err
		}
	}

	if err := bw.Flush(); err != nil {
		return "", err
	}
	if err := dst.Sync(); err != nil {
		return "", fmt.Errorf("branch: sync temp: %w", err)
	}
	if err := dst.Close(); err != nil {
		return "", fmt.Errorf("branch: close temp: %w", err)
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return "", fmt.Errorf("branch: commit: %w", err)
	}
	committed = true
	return outPath, nil
}

func lastUserText(msgs []provider.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != provider.RoleUser || IsAgentNote(msgs[i]) {
			continue
		}
		if text := strings.TrimSpace(firstTextFromMessage(msgs[i])); text != "" {
			return text
		}
	}
	return ""
}

// TreeNode is one entry in the branch tree returned by
// BuildSessionTree. Children are populated by linking on Parent ID.
type TreeNode struct {
	Summary  SessionSummary
	Meta     SessionMeta
	Children []*TreeNode
}

// BuildSessionTree loads every session in the cwd dir and returns
// the forest rooted at parentless sessions, with each non-root
// session placed under its parent. Used by /session tree to render
// the branch hierarchy.
func BuildSessionTree(root, cwd string) []*TreeNode {
	dir := SessionsDir(root, cwd)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	nodes := make(map[string]*TreeNode)
	order := []string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		summary := describeSession(path)
		meta, _ := readSessionMeta(path)
		if meta.ID == "" {
			continue
		}
		nodes[meta.ID] = &TreeNode{Summary: summary, Meta: meta}
		order = append(order, meta.ID)
	}
	return linkSessionTreeNodes(nodes, order)
}

// BuildSessionTreeStrict is the complete-read counterpart to the permissive
// forest builder. It validates every session file before linking any node, so
// callers that need a complete forest cannot silently omit malformed members.
func BuildSessionTreeStrict(root, cwd string) ([]*TreeNode, error) {
	dir := SessionsDir(root, cwd)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("build session tree: read directory: %w", err)
	}
	nodes := make(map[string]*TreeNode)
	order := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		snapshot, err := ReadSessionSnapshot(path)
		if err != nil {
			return nil, fmt.Errorf("build session tree: read %q: %w", path, err)
		}
		if snapshot.Meta.ID == "" {
			return nil, fmt.Errorf("build session tree: %q has no session id", path)
		}
		summary := SessionSummary{
			Path:          path,
			Started:       snapshot.Meta.Started,
			Model:         snapshot.Meta.Model,
			Provider:      snapshot.Meta.Provider,
			MessageCount:  len(snapshot.Messages),
			FirstUserText: firstUserTextFromMessages(snapshot.Messages),
			Title:         snapshot.Meta.Title,
		}
		if len(snapshot.UsageCheckpoints) > 0 {
			summary.TotalCost = snapshot.UsageCheckpoints[len(snapshot.UsageCheckpoints)-1].Cumulative.CostUSD
		}
		if _, exists := nodes[snapshot.Meta.ID]; exists {
			return nil, fmt.Errorf("build session tree: duplicate session id %q", snapshot.Meta.ID)
		}
		nodes[snapshot.Meta.ID] = &TreeNode{Summary: summary, Meta: snapshot.Meta}
		order = append(order, snapshot.Meta.ID)
	}
	return linkSessionTreeNodes(nodes, order), nil
}

// BuildSessionTreeFamilyStrict locates the current session using lightweight
// metadata headers, then strictly validates only that root and its descendants.
// A corrupt unrelated root in the same cwd bucket must not hide an otherwise
// readable current family, while a corrupt member of the selected family still
// fails the whole preflight.
func BuildSessionTreeFamilyStrict(root, cwd, currentPath string) ([]*TreeNode, error) {
	return BuildSessionTreeFamilyStrictContext(context.Background(), root, cwd, currentPath)
}

// BuildSessionTreeFamilyStrictContext is the cancellation-aware counterpart
// to BuildSessionTreeFamilyStrict. It performs all filesystem reads on behalf
// of callers that must remain responsive while a family is being discovered.
func BuildSessionTreeFamilyStrictContext(ctx context.Context, root, cwd, currentPath string) ([]*TreeNode, error) {
	roots, err := buildSessionTreeFamilyContext(ctx, root, cwd, currentPath)
	if err != nil || len(roots) == 0 {
		return roots, err
	}
	var validate func(*TreeNode) error
	validate = func(node *TreeNode) error {
		if err := contextErr(ctx); err != nil {
			return err
		}
		snapshot, err := readSessionSnapshot(ctx, node.Summary.Path)
		if err != nil {
			return fmt.Errorf("build session family: read %q: %w", node.Summary.Path, err)
		}
		if snapshot.Meta.ID != node.Meta.ID {
			return fmt.Errorf("build session family: session id changed in %q", node.Summary.Path)
		}
		node.Meta = snapshot.Meta
		node.Summary = SessionSummary{
			Path:          node.Summary.Path,
			Started:       snapshot.Meta.Started,
			Model:         snapshot.Meta.Model,
			Provider:      snapshot.Meta.Provider,
			MessageCount:  len(snapshot.Messages),
			FirstUserText: firstUserTextFromMessages(snapshot.Messages),
			Title:         snapshot.Meta.Title,
		}
		if len(snapshot.UsageCheckpoints) > 0 {
			node.Summary.TotalCost = snapshot.UsageCheckpoints[len(snapshot.UsageCheckpoints)-1].Cumulative.CostUSD
		}
		for _, child := range node.Children {
			if err := validate(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := validate(roots[0]); err != nil {
		return nil, err
	}
	return roots, nil
}

// BuildSessionTreeFamilyContext discovers the current family from metadata
// headers. Consumers that read every member themselves can start that work in
// their preferred order without a redundant whole-family snapshot pass.
func BuildSessionTreeFamilyContext(ctx context.Context, root, cwd, currentPath string) ([]*TreeNode, error) {
	return buildSessionTreeFamilyContext(ctx, root, cwd, currentPath)
}

func buildSessionTreeFamilyContext(ctx context.Context, root, cwd, currentPath string) ([]*TreeNode, error) {
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	if currentPath == "" {
		return nil, errors.New("build session family: current path is empty")
	}
	dir := SessionsDir(root, cwd)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("build session family: read directory: %w", err)
	}
	cleanCurrent := filepath.Clean(currentPath)
	nodes := make(map[string]*TreeNode)
	order := make([]string, 0, len(entries))
	for _, entry := range entries {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		meta, err := readSessionMetaHeader(path)
		if err != nil {
			if filepath.Clean(path) == cleanCurrent {
				return nil, fmt.Errorf("build session family: read current metadata %q: %w", path, err)
			}
			// A file whose header is unreadable cannot be associated with the
			// selected family. Valid descendants are linked below and fully
			// preflighted; unrelated corrupt roots stay out of this family.
			continue
		}
		if _, exists := nodes[meta.ID]; exists {
			return nil, fmt.Errorf("build session family: duplicate session id %q", meta.ID)
		}
		nodes[meta.ID] = &TreeNode{
			Summary: SessionSummary{Path: path, Started: meta.Started, Model: meta.Model, Provider: meta.Provider},
			Meta:    meta,
		}
		order = append(order, meta.ID)
	}
	roots := linkSessionTreeNodes(nodes, order)
	var familyRoot *TreeNode
	for _, candidate := range roots {
		if treeNodeContainsPath(candidate, cleanCurrent) {
			familyRoot = candidate
			break
		}
	}
	if familyRoot == nil {
		return nil, fmt.Errorf("build session family: current path %q is not in the session forest", currentPath)
	}
	return []*TreeNode{familyRoot}, nil
}

func readSessionMetaHeader(path string) (SessionMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return SessionMeta{}, err
	}
	defer f.Close()
	return decodeSessionMetaHeader(f)
}

func decodeSessionMetaHeader(f io.Reader) (SessionMeta, error) {
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return SessionMeta{}, err
	}
	line = bytes.TrimSpace(line)
	var row sessionLine
	if err := json.Unmarshal(line, &row); err != nil {
		return SessionMeta{}, err
	}
	if row.Type != "meta" || row.Meta == nil || row.Meta.ID == "" {
		return SessionMeta{}, errors.New("first row is not a valid meta row")
	}
	return *row.Meta, nil
}

func treeNodeContainsPath(node *TreeNode, path string) bool {
	if node == nil {
		return false
	}
	if filepath.Clean(node.Summary.Path) == filepath.Clean(path) {
		return true
	}
	for _, child := range node.Children {
		if treeNodeContainsPath(child, path) {
			return true
		}
	}
	return false
}

func linkSessionTreeNodes(nodes map[string]*TreeNode, order []string) []*TreeNode {
	var roots []*TreeNode
	for _, id := range order {
		n := nodes[id]
		if n.Meta.Parent == "" {
			roots = append(roots, n)
			continue
		}
		if parent, ok := nodes[n.Meta.Parent]; ok {
			parent.Children = append(parent.Children, n)
		} else {
			// Parent file missing (was manually deleted). Treat as a root so it
			// still shows up in the tree.
			roots = append(roots, n)
		}
	}
	return roots
}

// scanSessionMeta reads JSONL rows without hydrating transcript content and
// returns the latest valid metadata row. Listing and ID lookup only need this
// small projection; full snapshot validation remains the responsibility of
// resume, export, branching, and tree preflight callers.
func scanSessionMeta(path string) (meta SessionMeta, err error) {
	return scanSessionMetaContext(context.Background(), path)
}

func scanSessionMetaContext(ctx context.Context, path string) (meta SessionMeta, err error) {
	if err := contextErr(ctx); err != nil {
		return SessionMeta{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return SessionMeta{}, err
	}
	defer f.Close()

	var sawMeta bool
	err = forEachStrictJSONLLineContext(ctx, f, func(line []byte, lineNo int) error {
		var head sessionLineHead
		if err := json.Unmarshal(line, &head); err != nil {
			return fmt.Errorf("line %d: invalid JSON: %w", lineNo, err)
		}
		if head.Type == "" {
			return fmt.Errorf("line %d: missing row type", lineNo)
		}
		if !sawMeta && head.Type != "meta" {
			return fmt.Errorf("line %d: first row is not meta", lineNo)
		}
		switch head.Type {
		case "meta":
			var row struct {
				Meta *SessionMeta `json:"meta"`
			}
			if err := json.Unmarshal(line, &row); err != nil {
				return fmt.Errorf("line %d: invalid meta row: %w", lineNo, err)
			}
			if row.Meta == nil || row.Meta.ID == "" {
				return fmt.Errorf("line %d: meta row has no session id", lineNo)
			}
			meta = *row.Meta
			sawMeta = true
		case "message", "compaction", "usage", "rename", "extension_state":
			// These rows are intentionally not hydrated here.
		default:
			return fmt.Errorf("line %d: unknown row type %q", lineNo, head.Type)
		}
		return nil
	})
	if err != nil {
		return SessionMeta{}, fmt.Errorf("session metadata %q: %w", path, err)
	}
	if !sawMeta {
		return SessionMeta{}, fmt.Errorf("session metadata %q: file is empty", path)
	}
	return meta, nil
}

// readSessionMeta returns the latest validated metadata for path without
// reconstructing its transcript. Full snapshot validation is performed by
// callers that need messages rather than listing metadata.
func readSessionMeta(path string) (SessionMeta, error) {
	return scanSessionMeta(path)
}

// FindSessionByID looks up a session file in root/cwd whose meta id
// matches. Used by /session tree when the user picks an entry. O(n)
// over the files in the dir; the list is small in practice.
func FindSessionByID(root, cwd, id string) string {
	dir := SessionsDir(root, cwd)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		meta, err := scanSessionMeta(path)
		if err != nil {
			continue
		}
		if meta.ID == id {
			return path
		}
	}
	return ""
}

// FindManagedSessionByID looks up a transcript UUID or daemon ID across zut's managed
// session stores, independent of cwd. A nil error and empty path mean no
// matching session was found. Directory enumeration, cancellation, and
// duplicate-ID failures are returned to the caller. Candidate files that
// cannot be inspected or whose headers are unreadable or invalid are ignored
// because they cannot be associated with a requested UUID.
func FindManagedSessionByID(ctx context.Context, root, id string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New("find managed session: root is empty")
	}
	if strings.TrimSpace(id) == "" {
		return "", errors.New("find managed session: id is empty")
	}

	var matches []string
	if err := walkManagedSessionHeaders(ctx, root, func(path string, meta SessionMeta) {
		match := meta.ID == id
		// UUID lookup remains header-only and tolerant of corrupt bodies.
		// Runtime aliases can be appended by later daemon lifetimes.
		if len(id) == 12 && sessionMetaNamesDaemonID(ctx, path, id) {
			if latest, err := scanSessionMetaContext(ctx, path); err == nil {
				for _, alias := range latest.DaemonIDs {
					if alias == id {
						match = true
					}
				}
			}
		}
		if match {
			matches = append(matches, path)
		}
	}); err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("find managed session: UUID %q is ambiguous", id)
	}
	return matches[0], nil
}

// ManagedSessionParents returns the parent links from managed transcript headers.
// Ambiguous session IDs are returned separately and must not be followed.
func ManagedSessionParents(ctx context.Context, root string) (map[string]string, map[string]bool, error) {
	parents := make(map[string]string)
	ambiguous := make(map[string]bool)
	err := walkManagedSessionHeaders(ctx, root, func(_ string, meta SessionMeta) {
		if _, exists := parents[meta.ID]; exists {
			ambiguous[meta.ID] = true
		}
		parents[meta.ID] = meta.Parent
	})
	return parents, ambiguous, err
}

func walkManagedSessionHeaders(ctx context.Context, root string, visit func(string, SessionMeta)) error {
	if strings.TrimSpace(root) == "" {
		return errors.New("find managed session: root is empty")
	}
	stores := []string{root}
	agentsDir := filepath.Join(root, "sessions", "agents")
	agents, err := os.ReadDir(agentsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("find managed session: read agent stores: %w", err)
	}
	if err == nil {
		for _, entry := range agents {
			if entry.IsDir() {
				stores = append(stores, filepath.Join(agentsDir, entry.Name()))
			}
		}
	}

	for _, store := range stores {
		if err := walkManagedStoreHeaders(ctx, store, visit); err != nil {
			return err
		}
	}
	return contextErr(ctx)
}

func walkManagedStoreHeaders(ctx context.Context, root string, visit func(string, SessionMeta)) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	dir := filepath.Join(root, "sessions")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find managed session: read %q: %w", dir, err)
	}
	for _, bucket := range entries {
		if err := contextErr(ctx); err != nil {
			return err
		}
		if bucket.Type()&os.ModeSymlink != 0 || !bucket.IsDir() || bucket.Name() == "agents" || !isSessionBucketName(bucket.Name()) {
			continue
		}
		bucketPath := filepath.Join(dir, bucket.Name())
		files, err := os.ReadDir(bucketPath)
		if err != nil {
			return fmt.Errorf("find managed session: read %q: %w", bucketPath, err)
		}
		for _, file := range files {
			if err := contextErr(ctx); err != nil {
				return err
			}
			if file.Type()&os.ModeSymlink != 0 || file.IsDir() || !strings.HasSuffix(file.Name(), ".jsonl") {
				continue
			}
			path := filepath.Join(bucketPath, file.Name())
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			meta, err := readSessionMetaHeader(path)
			if err != nil || meta.CWD == "" || filepath.Clean(SessionsDir(root, meta.CWD)) != filepath.Clean(bucketPath) {
				continue
			}
			visit(path, meta)
		}
	}
	return nil
}

// sessionMetaNamesDaemonID reports whether any meta row in the transcript lists
// id in daemon_ids. It only prefilters candidates: the caller decides ownership
// from the latest metadata. Every row is read, but rows that open with another
// type are discarded unbuffered and undecoded, however large their bodies are.
// Rows with any other opening may be meta rows written differently, so they get
// the same check as meta rows. Unreadable files and cancellation report false.
func sessionMetaNamesDaemonID(ctx context.Context, path, id string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, sessionPrefilterBufferSize)
	var row []byte
	for ctx.Err() == nil {
		chunk, err := r.ReadSlice('\n')
		skip := startsOtherSessionRow(chunk)
		row = row[:0]
		for {
			if !skip {
				row = append(row, chunk...)
			}
			if !errors.Is(err, bufio.ErrBufferFull) || ctx.Err() != nil {
				break
			}
			chunk, err = r.ReadSlice('\n')
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return false
		}
		if !skip && metaRowNamesDaemonID(row, id) {
			return true
		}
		if err != nil {
			return false
		}
	}
	return false
}

// startsOtherSessionRow reports whether the row beginning plainly declares a
// type other than meta. An escaped or unterminated type is not plain.
func startsOtherSessionRow(start []byte) bool {
	rest, ok := bytes.CutPrefix(start, []byte(`{"type":"`))
	if !ok {
		return false
	}
	name, _, ok := bytes.Cut(rest, []byte(`"`))
	return ok && string(name) != "meta" && bytes.IndexByte(name, '\\') < 0
}

// metaRowNamesDaemonID decodes row only if it could spell id, either literally
// or through Unicode escapes.
func metaRowNamesDaemonID(row []byte, id string) bool {
	if !bytes.Contains(row, []byte(id)) && !bytes.Contains(row, []byte(`\u`)) {
		return false
	}
	var decoded struct {
		Type string `json:"type"`
		Meta *struct {
			DaemonIDs []string `json:"daemon_ids"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(row, &decoded); err != nil || decoded.Type != "meta" || decoded.Meta == nil {
		return false
	}
	return slices.Contains(decoded.Meta.DaemonIDs, id)
}

func isSessionBucketName(name string) bool {
	if len(name) != 16 {
		return false
	}
	for _, r := range name {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// firstUserPrompt scans forward from the current source position
// looking for the first user-role message and returns its text.
// Used to build a humane export filename. Uses Reader instead of
// Scanner so a very large JSONL row before the first user prompt
// cannot trip Scanner's token limit.
func firstUserPrompt(src io.Reader) (string, error) {
	r := bufio.NewReader(src)
	for {
		lineBytes, err := r.ReadBytes('\n')
		if len(lineBytes) > 0 {
			lineBytes = bytes.TrimRight(lineBytes, "\r\n")
			var line sessionLine
			if err := json.Unmarshal(lineBytes, &line); err == nil {
				if line.Type == "message" && line.Message != nil && line.Message.Role == "user" {
					b, _ := json.Marshal(line.Message)
					var m struct {
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					}
					_ = json.Unmarshal(b, &m)
					for _, c := range m.Content {
						if c.Text != "" {
							return c.Text, nil
						}
					}
				}
			}
		}
		if err == io.EOF {
			return "", nil
		}
		if err != nil {
			return "", err
		}
	}
}

// filenameFor builds a descriptive .zutsession filename from the
// session's start time and, when available, an excerpt of the
// first user prompt.
func filenameFor(started time.Time, id, firstPrompt string) string {
	base := started.UTC().Format("20060102-150405")
	if id != "" && len(id) >= 8 {
		base += "-" + id[:8]
	}
	slug := slugify(firstPrompt, 40)
	if slug != "" {
		base += "-" + slug
	}
	return base + PortableExt
}

// slugify lowercases, strips punctuation, collapses whitespace to
// hyphens, and truncates to max runes so it's safe as a filename.
func slugify(s string, max int) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	var out strings.Builder
	prevDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out.WriteRune(r)
			prevDash = false
		default:
			if !prevDash && out.Len() > 0 {
				out.WriteByte('-')
				prevDash = true
			}
		}
		if out.Len() >= max {
			break
		}
	}
	return strings.TrimRight(out.String(), "-")
}

// BranchSessionChecked materializes a fork from the registered parent, checking
// each opened parent file against the daemon's lookup identity when supplied.
func BranchSessionChecked(ctx context.Context, parentPath, root, cwd, version string, upTo int, hidden bool, historySegment *int, expected os.FileInfo) (string, error) {
	if expected != nil {
		ctx = context.WithValue(ctx, forkParentIdentityKey{}, expected)
	}
	if historySegment == nil {
		return branchSession(ctx, parentPath, root, cwd, version, upTo, hidden)
	}
	history, err := readSessionHistory(ctx, parentPath)
	if err != nil {
		return "", err
	}
	if *historySegment < 0 || *historySegment >= len(history.Segments) {
		return "", errors.New("branch: historical selection not found")
	}
	return branchSessionHiddenFromHistory(ctx, parentPath, root, cwd, version, history.Segments[*historySegment], upTo)
}

// IsSharedContextMessage reports whether message is a block about other
// sessions, parallel work or notes, which a branch made with
// WithoutSharedContext does not copy.
func IsSharedContextMessage(message provider.Message) bool {
	return isSharedContextMessage(message)
}

type forkWithoutSharedContextKey struct{}

// WithoutSharedContext makes BranchSessionChecked leave shared blocks out of
// the branch, for a fork that will never receive a current one.
func WithoutSharedContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, forkWithoutSharedContextKey{}, true)
}

func dropsSharedContext(ctx context.Context) bool {
	drop, _ := ctx.Value(forkWithoutSharedContextKey{}).(bool)
	return drop
}

type forkParentIdentityKey struct{}

func openForkParent(ctx context.Context, path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if expected, ok := ctx.Value(forkParentIdentityKey{}).(os.FileInfo); ok {
		actual, err := f.Stat()
		if err != nil || !os.SameFile(expected, actual) {
			_ = f.Close()
			return nil, errors.New("branch: parent transcript identity changed")
		}
	}
	return f, nil
}
