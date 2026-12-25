package parser

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// maxTrajectorySidecarBytes caps how much of a <uuid>.trajectory.json
// sidecar the parser will read. Real transcripts observed at the time
// of writing are well under 1 MB; the cap is a defense against a
// buggy or hostile sidecar writer dropping a multi-GB file in the
// session directory. See SECURITY.md ("Imports and new readers"):
// sidecars are treated as untrusted structured input.
const maxTrajectorySidecarBytes = 64 << 20

// Antigravity CLI sessions live under ~/.gemini/antigravity-cli/:
//
//   conversations/<uuid>.db      SQLite trajectory DB (newer CLI releases)
//   conversations/<uuid>.pb      AES-encrypted conversation stream
//   implicit/<uuid>.pb           AES-encrypted implicit conversation
//   brain/<uuid>/*.md(+.json)    plaintext task/plan/walkthrough docs
//   history.jsonl                user-prompt log (one row per turn)
//   cache/last_conversations.json   workspace -> conversationId
//
// Without the AES key (ANTIGRAVITY_KEY) we still produce a useful
// session from the brain/ artifacts and the matching history.jsonl
// rows. With the key we additionally append the decrypted transcript
// preview (raw extracted strings) as a synthetic assistant message.

const (
	antigravityCLIIDPrefix = "antigravity-cli:"

	// antigravityImplicitTag distinguishes implicit/<uuid>.pb from
	// conversations/<uuid>.pb in the storage ID. Both can exist for
	// the same UUID; without a tag they collide as
	// "antigravity-cli:<uuid>" and one record overwrites the other.
	// Hyphen keeps the tag inside the IsValidSessionID charset.
	antigravityImplicitTag = "implicit-"
)

func antigravityCLIPathID(name string) (string, string, bool) {
	for _, ext := range []string{".db", ".pb"} {
		if !strings.HasSuffix(name, ext) {
			continue
		}
		id := strings.TrimSuffix(name, ext)
		if IsValidSessionID(id) {
			return id, ext, true
		}
	}
	return "", "", false
}

// AntigravityCLIParseStatus carries sync-relevant parser metadata
// that is not part of the canonical session/message shape.
type AntigravityCLIParseStatus struct {
	// NeedsRetry is true when a high-resolution source failed to
	// decode and the parser returned lower-resolution fallback
	// messages instead. Sync can store the fallback while leaving
	// data_version stale so the next pass retries.
	NeedsRetry bool
	// summaryDigest condenses the summary values the parse read.
	summaryDigest string
}

// parseSessionWithStatus parses one CLI session into the canonical
// ParsedSession + messages shape and reports whether the result should be
// retried on the next sync. It is owned by the antigravityCLIProvider; the
// package-level ParseAntigravityCLISessionWithStatus entrypoint was folded onto
// the provider.
func (p *antigravityCLIProvider) parseSessionWithStatus(
	ctx context.Context, path, project, cwd, machine string,
) (*ParsedSession, []ParsedMessage, []ParsedUsageEvent, AntigravityCLIParseStatus, error) {
	var status AntigravityCLIParseStatus
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, nil, status, fmt.Errorf("stat %s: %w", path, err)
	}
	id, ext, ok := antigravityCLIPathID(filepath.Base(path))
	if !ok {
		return nil, nil, nil, status, fmt.Errorf(
			"invalid Antigravity CLI session filename: %s", path,
		)
	}
	// Root = two levels up from the source file
	// (conversations/<id>.db, conversations/<id>.pb, or implicit/<id>.pb).
	root := filepath.Dir(filepath.Dir(path))
	// Tag implicit/ sessions so they don't collide with the
	// conversations/ entry that may share the same UUID.
	storageID := id
	if filepath.Base(filepath.Dir(path)) == "implicit" {
		storageID = antigravityImplicitTag + id
	}

	var messages []ParsedMessage
	var usageEvents []ParsedUsageEvent
	var hasTrajectory bool
	// parentCascadeID is reader-owned lineage metadata from the sidecar.
	// It is independent of which source wins transcript coverage, so a
	// lagging sidecar can still contribute an authoritative parent pointer.
	var parentCascadeID string
	// hasGenMetadata records whether the .db source carried gen_metadata
	// rows. Combined with the FINAL usageEvents (after the sidecar gap-fill
	// below) it flags a gen_metadata table that decoded into zero usage.
	var hasGenMetadata bool
	transcriptFidelity := TranscriptFidelitySummary
	// sourceVersion is the schema-fingerprint label of the .db source; it
	// stays empty for legacy .pb and sidecar-only sessions where no schema
	// is available, so SourceVersion is never fabricated.
	var sourceVersion string
	// The brain transcript fills steps the database left empty, and stands
	// in for a database that yields nothing. A read error matters only in
	// the second case, so it is held until a fallback needs the transcript.
	brainTranscriptEntries, brainTranscriptErr := readAntigravityBrainTranscript(
		ctx, antigravityBrainTranscriptPath(root, id),
	)
	if os.IsNotExist(brainTranscriptErr) {
		brainTranscriptErr = nil
	}
	historyMsgs := collectAntigravityHistoryMessages(
		filepath.Join(root, "history.jsonl"), id,
	)
	historyPrompts := make(map[string]struct{}, len(historyMsgs))
	for _, msg := range historyMsgs {
		// SQLite decoding trims outer whitespace before normalization.
		historyPrompts[strings.TrimSpace(msg.Content)] = struct{}{}
	}

	var dbResult antigravityStepLoadResult
	var dbErr error
	var dbOK bool
	if ext == ".db" {
		dbResult, dbErr = loadAntigravityCLIDBSteps(ctx, path)
		// Fills patch gaps in a database that decodes; a database that
		// yields nothing of its own is replaced by a copy below instead.
		dbOK = dbErr == nil &&
			hasDisplayableAntigravityCLITrajectoryMessage(dbResult.messages)
		if dbOK && brainTranscriptErr == nil {
			dbResult = fillAntigravityDBStepsFromBrain(dbResult, brainTranscriptEntries)
		}
		for i := range dbResult.messages {
			normalizeAntigravityCLIUserMessage(&dbResult.messages[i], historyPrompts)
		}
	}
	brainTranscriptSteps := renderAntigravityBrainTranscriptSteps(
		brainTranscriptEntries,
	)
	brainTranscriptMsgs := make([]ParsedMessage, len(brainTranscriptSteps))
	for i := range brainTranscriptSteps {
		msg := &brainTranscriptSteps[i].msg
		normalizeAntigravityCLIUserMessage(msg, historyPrompts)
		brainTranscriptMsgs[i] = *msg
	}
	brainTranscriptOK := hasDisplayableAntigravityCLITrajectoryMessage(
		brainTranscriptMsgs,
	)

	if ext == ".db" {
		sourceVersion = dbResult.sourceVersion
		hasGenMetadata = dbResult.hasGenMetadata
		// gen_metadata token usage describes the session's actual
		// consumption no matter which transcript source wins below.
		// The sidecar also extracts generatorMetadata usage, but
		// gen_metadata events win and sidecar events only fill the gap
		// (unreadable DB or missing gen_metadata table) so the same
		// generation is never counted twice.
		usageEvents = dbResult.usageEvents
		if brainTranscriptOK && dbErr == nil {
			brainTranscriptMsgs, usageEvents = applyAntigravityBrainStepMetadata(
				brainTranscriptSteps, dbResult,
			)
		}

		// If the database yields nothing, prefer a fallback that covers every step.
		sidecarPath := strings.TrimSuffix(path, ".db") + ".trajectory.json"
		tRes, tErr := parseAntigravityCLITrajectory(
			ctx, sidecarPath, dbResult.executors,
		)
		for i := range tRes.messages {
			normalizeAntigravityCLIUserMessage(&tRes.messages[i], historyPrompts)
		}
		if tErr == nil {
			parentCascadeID = tRes.parentCascadeID
		}
		sidecarOK := tErr == nil &&
			hasDisplayableAntigravityCLITrajectoryMessage(tRes.messages)
		sidecarCovers := dbErr != nil || dbResult.rawStepCount == 0 ||
			tRes.rawSteps >= dbResult.rawStepCount
		brainTranscriptCovers := dbErr == nil &&
			antigravityBrainTranscriptCoversDB(brainTranscriptSteps, dbResult.steps)
		switch {
		case dbOK:
			messages = mergeAntigravityDBHistoryMessages(
				dbResult.messages, historyMsgs,
			)
			hasTrajectory = true
			transcriptFidelity = TranscriptFidelityFull
		case sidecarOK && sidecarCovers:
			messages = tRes.messages
			hasTrajectory = true
			transcriptFidelity = TranscriptFidelityFull
		case brainTranscriptErr != nil:
			return nil, nil, nil, status, brainTranscriptErr
		case brainTranscriptOK && brainTranscriptCovers:
			// Coverage checks SQLite steps only. A prompt that neither
			// SQLite nor the brain log has written yet is still in
			// history.jsonl.
			messages = appendMissingAntigravityHistoryMessages(
				brainTranscriptMsgs, historyMsgs,
			)
			hasTrajectory = true
			transcriptFidelity = TranscriptFidelityFull
		case sidecarOK:
			// Partial sidecar and an undecodable DB: store the best
			// available transcript but leave the row stale so the next
			// pass re-parses once agy-reader catches up.
			messages = tRes.messages
			hasTrajectory = true
			status.NeedsRetry = true
		case dbErr == nil && brainTranscriptOK:
			// A partial brain log can miss user turns that history.jsonl
			// recorded, so fold those back in.
			messages = appendMissingAntigravityHistoryMessages(
				brainTranscriptMsgs, historyMsgs,
			)
			hasTrajectory = true
			status.NeedsRetry = true
		case dbErr != nil || dbResult.rawStepCount > 0:
			status.NeedsRetry = true
		}
		// Coverage gates usage just like the transcript: a lagging
		// sidecar carries only the generations it has seen, and
		// persisting those would underreport totals on a row that
		// looks current. sidecarCovers stays true when the DB offers
		// no coverage signal (unreadable or zero rows), so gap-fill
		// still applies there.
		if len(usageEvents) == 0 && tErr == nil && sidecarCovers {
			usageEvents = tRes.usageEvents
		}
	} else {
		// Legacy .pb: the file itself is AES-encrypted, so the sidecar is
		// the only high-fidelity decode and every fallback (history rows,
		// brain docs, decrypt preview) is strictly lower fidelity. Use any
		// sidecar that parses with displayable content -- no mtime gate;
		// .pb files are no longer produced, so their sidecars are final,
		// and even a sidecar older than the .pb beats the fallbacks.
		sidecarPath := strings.TrimSuffix(path, ".pb") + ".trajectory.json"
		if tRes, err := parseAntigravityCLITrajectory(
			ctx, sidecarPath, nil,
		); err == nil {
			for i := range tRes.messages {
				normalizeAntigravityCLIUserMessage(&tRes.messages[i], historyPrompts)
			}
			parentCascadeID = tRes.parentCascadeID
			// Usage events flow whenever the sidecar parses, even when
			// no message is displayable, matching the message-less
			// usage stance of the .db branch. The displayable gate
			// below applies to the transcript decision only. A
			// metadata-only sidecar can therefore pair usage events
			// with a history/decrypt transcript; events without a
			// generation timestamp bucket at session start in daily
			// usage (occurred_at stored as NULL, COALESCEd to
			// started_at).
			usageEvents = tRes.usageEvents
			if hasDisplayableAntigravityCLITrajectoryMessage(tRes.messages) {
				messages = tRes.messages
				hasTrajectory = true
				transcriptFidelity = TranscriptFidelityFull
			}
		}
		if !hasTrajectory && brainTranscriptErr != nil {
			return nil, nil, nil, status, brainTranscriptErr
		}
		if !hasTrajectory && brainTranscriptOK {
			// .pb sessions have no step rows to prove coverage, so history
			// prompts the brain log missed are folded back in.
			messages = appendMissingAntigravityHistoryMessages(
				brainTranscriptMsgs, historyMsgs,
			)
			hasTrajectory = true
			transcriptFidelity = TranscriptFidelityFull
		}
	}

	if !hasTrajectory {
		messages = historyMsgs
	}
	messages = append(
		messages,
		collectAntigravityBrainMessages(
			filepath.Join(root, "brain", id),
		)...,
	)

	// Last resort for legacy .pb archives: AES decrypt via
	// ANTIGRAVITY_KEY; the sidecar and history fallbacks above
	// take precedence.
	if ext == ".pb" && !hasTrajectory && hasAntigravityKey() {
		if extra, ok := decryptAntigravityCLITranscript(path); ok {
			messages = append(messages, extra)
		}
	}

	if ext == ".db" && dbErr != nil && !hasTrajectory {
		// Fail closed when the SQLite database could not be read and no
		// trajectory sidecar supplied the transcript. This provider
		// force-replaces stored messages, so a brain transcript, history
		// prompts, or an empty session would delete archived replies. The
		// parse error keeps the stored session, and sync retries failed
		// files.
		return nil, nil, nil, status, dbErr
	}

	sort.SliceStable(messages, func(i, j int) bool {
		return messages[i].Timestamp.Before(messages[j].Timestamp)
	})
	for i := range messages {
		messages[i].Ordinal = i
	}

	historyPath := filepath.Join(root, "history.jsonl")
	if cwd == "" {
		workspace := buildAntigravityCLIProjectMap(root)[id]
		if workspace == "" {
			workspace = inferAntigravityProjectFromHistoryFallback(
				historyPath, messages, info.ModTime(),
			)
		}
		cwd = normalizeAntigravityCLIWorkspace(workspace)
		if project == "" {
			project = workspace
		}
	}
	if project == "" {
		project = cwd
	}
	// project is the raw workspace filesystem path recorded by history.jsonl.
	// Keep an absolute workspace unchanged as Cwd, but run the project through
	// the shared cwd normalizer so sessions from different
	// git worktrees of the same repo resolve to one project, matching how
	// the Codex and Claude providers normalize their own cwd hints. A
	// path-rewritten parse (remote sync) describes another machine's
	// filesystem, so it keeps the lexical rules but skips local git-root
	// discovery: the remote workspace path could name an unrelated
	// repository that happens to exist on the importing host.
	if project != "" {
		projectCtx := ctx
		if p.Config.PathRewriter != nil {
			projectCtx = WithoutFilesystemProjectDiscovery(projectCtx)
		}
		if normalized := ExtractProjectFromCwdWithBranchContext(
			projectCtx, project, "",
		); normalized != "" {
			project = normalized
		}
	}

	var firstMessage string
	var userCount int
	var startedAt, endedAt time.Time
	for _, m := range messages {
		if isAntigravityUserTurn(m) {
			userCount++
			if firstMessage == "" && m.Content != "" {
				firstMessage = truncate(
					strings.ReplaceAll(m.Content, "\n", " "),
					300,
				)
			}
		}
		if !m.Timestamp.IsZero() {
			if startedAt.IsZero() || m.Timestamp.Before(startedAt) {
				startedAt = m.Timestamp
			}
			if m.Timestamp.After(endedAt) {
				endedAt = m.Timestamp
			}
		}
	}
	if startedAt.IsZero() {
		startedAt = info.ModTime()
	}
	if endedAt.IsZero() {
		endedAt = info.ModTime()
	}

	var size int64
	var mtime int64
	effInfo, statErr := AntigravityCLIFileInfo(path)
	if statErr == nil {
		size = effInfo.Size()
		mtime = effInfo.ModTime().UnixNano()
	} else {
		size = info.Size()
		mtime = info.ModTime().UnixNano()
	}

	sess := &ParsedSession{
		ID:                 antigravityCLIIDPrefix + storageID,
		Project:            project,
		Cwd:                cwd,
		Machine:            machine,
		Agent:              AgentAntigravityCLI,
		FirstMessage:       firstMessage,
		StartedAt:          startedAt,
		EndedAt:            endedAt,
		MessageCount:       len(messages),
		UserMessageCount:   userCount,
		SourceVersion:      sourceVersion,
		TranscriptFidelity: transcriptFidelity,
		File: FileInfo{
			Path:  path,
			Size:  size,
			Mtime: mtime,
		},
	}
	summaries := loadAntigravitySummaries(ctx, root)
	status.summaryDigest = summaries.fingerprintDigest(id)
	if parentCascadeID == "" {
		// Without the reader sidecar, the summary store still names the
		// conversation that started a sub-agent conversation.
		parentCascadeID = summaries.parent(id)
	}
	if parentCascadeID != "" && !strings.EqualFold(parentCascadeID, id) {
		sess.ParentSessionID = antigravityCLIIDPrefix + parentCascadeID
		sess.RelationshipType = RelSubagent
	}
	accumulateMessageTokenUsage(sess, messages)
	applyUsageEventTokenTotals(sess, usageEvents)
	// Flag gen_metadata that decoded into zero usage. Computed from the FINAL
	// usageEvents, so a session whose gen_metadata failed to decode but whose
	// trajectory sidecar supplied usage via the gap-fill above is not flagged.
	sess.GenMetadataWithoutUsage = hasGenMetadata && len(usageEvents) == 0
	for i := range usageEvents {
		usageEvents[i].SessionID = sess.ID
	}
	if len(messages) == 0 {
		// Skip empty SQLite stubs with no steps, no trajectory, and no usage
		// metadata so zero-message placeholder DBs do not pollute sessions.
		if ext == ".db" && dbResult.rawStepCount == 0 && !hasTrajectory &&
			!hasGenMetadata && len(usageEvents) == 0 {
			return nil, nil, nil, status, nil
		}
		// Skip undecryptable implicit/*.pb stubs that yield no messages,
		// no trajectory sidecar, and no usage events. Implicit streams with
		// history, brain artifacts, sidecars, or usage still parse under
		// their distinct implicit- storage ID.
		if ext == ".pb" && filepath.Base(filepath.Dir(path)) == "implicit" &&
			!hasTrajectory && len(usageEvents) == 0 {
			return nil, nil, nil, status, nil
		}
		// Usage events still flow for message-less parses (e.g. an
		// undecodable DB with gen_metadata) so daily usage analytics
		// match the event-derived session totals stamped above.
		return sess, nil, usageEvents, status, nil
	}
	return sess, messages, usageEvents, status, nil
}

func normalizeAntigravityCLIWorkspace(workspace string) string {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return ""
	}
	if strings.HasPrefix(workspace, "/") || strings.HasPrefix(workspace, `\\`) {
		return workspace
	}
	if len(workspace) >= 3 && workspace[1] == ':' &&
		(workspace[2] == '/' || workspace[2] == '\\') {
		letter := workspace[0]
		if letter >= 'A' && letter <= 'Z' || letter >= 'a' && letter <= 'z' {
			return workspace
		}
	}
	return ""
}

func loadAntigravityCLIDBSteps(ctx context.Context,
	path string,
) (antigravityStepLoadResult, error) {
	// An uninitialized zero-byte .db without WAL frames has no SQLite schema
	// yet (SQLite opens it as an empty DB and fails with "no such table: steps").
	// Treat it as an empty step set so orphaned placeholder files are skipped
	// cleanly instead of logging recurring sync errors; non-empty corrupt or
	// schema-drifted DBs still open SQLite and fail closed below.
	if info, statErr := os.Stat(path); statErr == nil &&
		info.Size() == 0 && !sqliteWALHasFrames(path+"-wal") {
		return antigravityStepLoadResult{}, nil
	}
	result, err := loadAntigravityCLIDBStepsWithOptions(
		ctx, path, sqliteReadOptions{},
	)
	if err != nil && !sqliteWALHasFrames(path+"-wal") {
		// When a WAL database has been cleanly checkpointed and closed by
		// agy (unlinking .db-shm) on a read-only filesystem mount, SQLite
		// cannot create the shared-memory index in mode=ro and fails with
		// SQLITE_CANTOPEN. When no data-bearing -wal sidecar is present,
		// retry once with immutable=1 (stableSnapshot).
		if retry, retryErr := loadAntigravityCLIDBStepsWithOptions(
			ctx, path, sqliteReadOptions{stableSnapshot: true},
		); retryErr == nil {
			return retry, nil
		}
	}
	return result, err
}

func loadAntigravityCLIDBStepsWithOptions(
	ctx context.Context,
	path string,
	opts sqliteReadOptions,
) (antigravityStepLoadResult, error) {
	db, err := openSQLiteReadOnly(path, opts)
	if err != nil {
		return antigravityStepLoadResult{}, fmt.Errorf(
			"open antigravity cli db %s: %w", path, err,
		)
	}
	defer db.Close()
	// Schema-fingerprint label for the producing agy build, derived from the
	// same shared helper the IDE path uses so both classify identically.
	// Computed before step loading so a readable schema still carries the
	// agy-schema marker even when the step query fails and the parser falls
	// back to the trajectory sidecar (antigravitySourceVersion returns "" when
	// the schema itself is unreadable, so an undecodable .db is never labeled).
	sourceVersion := antigravitySourceVersion(ctx, db)
	result, err := loadAntigravityStepsWithRawCount(ctx, db)
	result.sourceVersion = sourceVersion
	if err != nil {
		return result, err
	}
	return result, nil
}

// antigravityBrainTranscriptCoversDB reports whether the brain transcript
// accounts for every SQLite step. Each step needs a transcript line at the
// same index. A decoded step and any user or planner step need a
// displayable line; for other undecodable steps, an empty line shows the
// step logged nothing. A missing line proves nothing, so it fails coverage.
func antigravityBrainTranscriptCoversDB(
	brainSteps []antigravityBrainTranscriptStep,
	dbSteps []antigravityLoadedStep,
) bool {
	displayable := make(map[int]bool, len(brainSteps))
	for _, bs := range brainSteps {
		// A tool output logs its text as the result of its call.
		displayable[bs.stepIndex] = displayable[bs.stepIndex] ||
			len(bs.msg.ToolResults) > 0 ||
			hasDisplayableAntigravityCLITrajectoryMessage(
				[]ParsedMessage{bs.msg},
			)
	}
	for _, step := range dbSteps {
		hasContent, logged := displayable[step.idx]
		if !logged {
			return false
		}
		needsContent := step.decoded ||
			step.kind == antigravityStepKindUserInput ||
			step.kind == antigravityStepKindPlannerResponse
		if needsContent && !hasContent {
			return false
		}
	}
	return true
}

func applyAntigravityBrainStepMetadata(
	brainSteps []antigravityBrainTranscriptStep,
	dbResult antigravityStepLoadResult,
) ([]ParsedMessage, []ParsedUsageEvent) {
	dbStepByIdx := make(map[int]ParsedMessage,
		len(dbResult.steps)+len(dbResult.metadataSteps))
	for _, s := range slices.Concat(dbResult.steps, dbResult.metadataSteps) {
		dbStepByIdx[s.idx] = s.msg
	}
	// Generation metadata describes model output, so only the model's own
	// entries take its model, tokens, and timestamp.
	brainTimeByIdx := make(map[int]time.Time, len(brainSteps))
	msgs := make([]ParsedMessage, len(brainSteps))
	for i, bs := range brainSteps {
		msg := bs.msg
		msgs[i] = msg
		if msg.Role != RoleAssistant {
			continue
		}
		if !msg.Timestamp.IsZero() {
			brainTimeByIdx[bs.stepIndex] = msg.Timestamp
		}
		if dbMsg, ok := dbStepByIdx[bs.stepIndex]; ok {
			if msg.Model == "" && dbMsg.Model != "" {
				msg.Model = dbMsg.Model
			}
			if msg.ReasoningEffort == "" && dbMsg.ReasoningEffort != "" {
				msg.ReasoningEffort = dbMsg.ReasoningEffort
			}
			if !msg.HasContextTokens && dbMsg.HasContextTokens {
				msg.ContextTokens = dbMsg.ContextTokens
				msg.HasContextTokens = true
			}
			if !msg.HasOutputTokens && dbMsg.HasOutputTokens {
				msg.OutputTokens = dbMsg.OutputTokens
				msg.HasOutputTokens = true
			}
		}
		msgs[i] = msg
	}
	usageEvents := slices.Clone(dbResult.usageEvents)
	for i := range usageEvents {
		if usageEvents[i].OccurredAt != "" || i >= len(dbResult.usageEventStepIndices) {
			continue
		}
		if ts, ok := brainTimeByIdx[dbResult.usageEventStepIndices[i]]; ok && !ts.IsZero() {
			usageEvents[i].OccurredAt = ts.Format(time.RFC3339Nano)
		}
	}
	return msgs, usageEvents
}

func mergeAntigravityDBHistoryMessages(
	dbMessages []ParsedMessage, history []ParsedMessage,
) []ParsedMessage {
	if len(dbMessages) == 0 || len(history) == 0 {
		return dbMessages
	}
	history = nonEmptyAntigravityHistoryMessages(history)
	if len(history) == 0 {
		return dbMessages
	}
	userCount := 0
	unmatchedTypedPrompt := false
	for _, msg := range dbMessages {
		if isAntigravityUserTurn(msg) {
			if msg.antigravityTypedPrompt && userCount < len(history) && normalizedAntigravityPrompt(msg.Content) != normalizedAntigravityPrompt(history[userCount].Content) {
				unmatchedTypedPrompt = true
			}
			userCount++
		}
	}
	// Positional overwrite would replace a typed prompt missing from history.
	if userCount != len(history) || unmatchedTypedPrompt {
		return appendMissingAntigravityHistoryMessages(
			dbMessages, history,
		)
	}
	historyIdx := 0
	for i := range dbMessages {
		if !isAntigravityUserTurn(dbMessages[i]) {
			continue
		}
		if historyIdx >= len(history) {
			return appendMissingAntigravityHistoryMessages(
				dbMessages, history,
			)
		}
		if !dbMessages[i].antigravityTypedPrompt {
			dbMessages[i].Content = history[historyIdx].Content
			dbMessages[i].ContentLength = len(history[historyIdx].Content)
		}
		if !history[historyIdx].Timestamp.IsZero() {
			dbMessages[i].Timestamp = history[historyIdx].Timestamp
		}
		historyIdx++
	}
	return dbMessages
}

// appendMissingAntigravityHistoryMessages appends history prompts that no
// existing user turn accounts for. Repeated prompts are matched one to one:
// first by exact timestamp, then by the same second (for sources that record
// whole seconds), then by text alone, so each history row keeps its own turn.
func appendMissingAntigravityHistoryMessages(
	dbMessages []ParsedMessage, history []ParsedMessage,
) []ParsedMessage {
	type existingUserTurn struct {
		key  string
		ts   time.Time
		used bool
		idx  int
	}
	var existing []existingUserTurn
	for idx, msg := range dbMessages {
		if isAntigravityUserTurn(msg) {
			if key := normalizedAntigravityPrompt(msg.Content); key != "" {
				existing = append(existing, existingUserTurn{key: key, ts: msg.Timestamp, idx: idx})
			}
		}
	}
	matchers := []func(existing, want time.Time) bool{
		func(existing, want time.Time) bool {
			return !existing.IsZero() && !want.IsZero() && existing.Equal(want)
		},
		func(existing, want time.Time) bool {
			return !existing.IsZero() && !want.IsZero() &&
				existing.Unix() == want.Unix()
		},
		func(time.Time, time.Time) bool { return true },
	}
	keys := make([]string, len(history))
	matched := make([]bool, len(history))
	for hIdx, msg := range history {
		keys[hIdx] = normalizedAntigravityPrompt(msg.Content)
		matched[hIdx] = keys[hIdx] == ""
	}
	for _, sameTurn := range matchers {
		for hIdx, msg := range history {
			if matched[hIdx] {
				continue
			}
			for i := range existing {
				if !existing[i].used && existing[i].key == keys[hIdx] &&
					sameTurn(existing[i].ts, msg.Timestamp) {
					existing[i].used = true
					matched[hIdx] = true
					if dbMessages[existing[i].idx].Timestamp.IsZero() && !slices.ContainsFunc(dbMessages[existing[i].idx+1:], func(m ParsedMessage) bool { return m.Timestamp.IsZero() }) {
						dbMessages[existing[i].idx].Timestamp = msg.Timestamp
					}
					break
				}
			}
		}
	}
	for hIdx, msg := range history {
		if !matched[hIdx] {
			dbMessages = append(dbMessages, msg)
		}
	}
	return dbMessages
}

func normalizedAntigravityPrompt(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func normalizeAntigravityCLIUserMessage(msg *ParsedMessage, history map[string]struct{}) {
	if !isAntigravityUserTurn(*msg) {
		return
	}
	if _, authored := history[strings.TrimSpace(msg.Content)]; authored {
		return
	}
	msg.Content = extractAntigravityCLIUserRequest(msg.Content)
	msg.ContentLength = len(msg.Content)
}

var antigravityCLIUserRequestRegex = regexp.MustCompile(
	`(?s)^<USER_REQUEST>(.*)</USER_REQUEST>\s*<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>\s*(?:<USER_SETTINGS_CHANGE>.*?</USER_SETTINGS_CHANGE>\s*)?$`,
)

// extractAntigravityCLIUserRequest recognizes the complete injected metadata tail.
// Literal tags, incomplete envelopes, and empty requests retain their source text.
func extractAntigravityCLIUserRequest(s string) string {
	if match := antigravityCLIUserRequestRegex.FindStringSubmatch(strings.TrimSpace(s)); match != nil {
		// Remove only the envelope's framing newlines, preserving prompt spacing.
		request, ok := strings.CutPrefix(match[1], "\r\n")
		if !ok {
			request = strings.TrimPrefix(request, "\n")
		}
		request, ok = strings.CutSuffix(request, "\r\n")
		if !ok {
			request = strings.TrimSuffix(request, "\n")
		}
		if strings.TrimSpace(request) != "" {
			return request
		}
	}
	return s
}

func nonEmptyAntigravityHistoryMessages(
	history []ParsedMessage,
) []ParsedMessage {
	var out []ParsedMessage
	for _, msg := range history {
		if strings.TrimSpace(msg.Content) == "" {
			continue
		}
		out = append(out, msg)
	}
	return out
}

func hasDisplayableAntigravityCLITrajectoryMessage(
	msgs []ParsedMessage,
) bool {
	for _, m := range msgs {
		if strings.TrimSpace(m.Content) != "" ||
			m.HasThinking ||
			len(m.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

// buildAntigravityProjectMap indirects antigravityProjectMapFromHistory so the
// discovery path can build the map once per root and tests can observe how
// often it runs.
var buildAntigravityProjectMap = antigravityProjectMapFromHistory

func buildAntigravityCLIProjectMap(root string) map[string]string {
	out := buildAntigravityProjectMap(filepath.Join(root, "history.jsonl"))
	// The current cache is newer than history and wins for matching IDs.
	maps.Copy(out, antigravityProjectMapFromLastConversations(
		filepath.Join(root, "cache", "last_conversations.json"),
	))
	// The cache keeps only each folder's latest conversation and current
	// history rows carry no conversation ID, so the summary store fills the
	// conversations they leave unmapped.
	for id, summary := range loadAntigravitySummaries(context.Background(), root).byID {
		if _, ok := out[id]; !ok && summary.workspace != "" {
			out[id] = summary.workspace
		}
	}
	return out
}

// antigravityProjectMapFromLastConversations reverses the current CLI cache's
// workspace -> conversationId object into the provider's
// conversationId -> workspace lookup shape.
func antigravityProjectMapFromLastConversations(path string) map[string]string {
	out := make(map[string]string)
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	root := gjson.ParseBytes(raw)
	if !root.IsObject() {
		return out
	}
	root.ForEach(func(workspace, conversationID gjson.Result) bool {
		id := strings.TrimSpace(conversationID.String())
		path := strings.TrimSpace(workspace.String())
		if id != "" && path != "" {
			if _, exists := out[id]; !exists {
				out[id] = path
			}
		}
		return true
	})
	return out
}

// antigravityProjectMapFromHistory reads history.jsonl and returns a
// map of conversationId -> workspace path.
func antigravityProjectMapFromHistory(path string) map[string]string {
	out := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		id := gjson.GetBytes(line, "conversationId").Str
		ws := gjson.GetBytes(line, "workspace").Str
		if id != "" && ws != "" {
			out[id] = ws
		}
	}
	return out
}

func inferAntigravityProjectFromHistoryFallback(
	historyPath string, messages []ParsedMessage, dbMtime time.Time,
) string {
	var sessionPrompt string
	var sessionTime time.Time
	for _, msg := range messages {
		if isAntigravityUserTurn(msg) && msg.Content != "" {
			sessionPrompt = msg.Content
			sessionTime = msg.Timestamp
			break
		}
	}

	if sessionPrompt == "" {
		return ""
	}
	if sessionTime.IsZero() {
		sessionTime = dbMtime
	}

	normSession := strings.ToLower(strings.Join(strings.Fields(sessionPrompt), " "))
	if len(normSession) < 3 {
		return ""
	}

	f, err := os.Open(historyPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	var bestWorkspace string
	var minDiff time.Duration
	var found bool
	var ambiguous bool

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		if gjson.GetBytes(line, "conversationId").Str != "" {
			continue
		}
		display := gjson.GetBytes(line, "display").Str
		workspace := gjson.GetBytes(line, "workspace").Str
		tsMS := gjson.GetBytes(line, "timestamp").Int()

		if display == "" || workspace == "" || tsMS == 0 {
			continue
		}

		normRow := strings.ToLower(strings.Join(strings.Fields(display), " "))
		if normRow != normSession {
			continue
		}

		rowTime := time.UnixMilli(tsMS)
		diff := rowTime.Sub(sessionTime)
		if diff < 0 {
			diff = -diff
		}
		if diff > 60*time.Second {
			continue
		}

		if !found {
			bestWorkspace = workspace
			minDiff = diff
			found = true
			ambiguous = false
		} else if diff < minDiff {
			bestWorkspace = workspace
			minDiff = diff
			ambiguous = false
		} else if diff == minDiff && workspace != bestWorkspace {
			ambiguous = true
		}
	}

	if found && !ambiguous {
		return bestWorkspace
	}
	return ""
}

// collectAntigravityHistoryMessages returns one user ParsedMessage
// per history.jsonl row matching the conversationId.
func collectAntigravityHistoryMessages(
	path, id string,
) []ParsedMessage {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []ParsedMessage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		cid := gjson.GetBytes(line, "conversationId").Str
		if cid != id {
			continue
		}
		display := gjson.GetBytes(line, "display").Str
		if display == "" {
			continue
		}
		tsMS := gjson.GetBytes(line, "timestamp").Int()
		out = append(out, ParsedMessage{
			Role:          RoleUser,
			Content:       display,
			ContentLength: len(display),
			Timestamp:     time.UnixMilli(tsMS),
		})
	}
	return out
}

// collectAntigravityBrainMessages reads brain/<id>/*.md plus
// sibling .metadata.json files and emits one assistant message
// per artifact.
func collectAntigravityBrainMessages(dir string) []ParsedMessage {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []ParsedMessage
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		ts, summary, artifactType := readAntigravityArtifactMeta(
			filepath.Join(dir, name+".metadata.json"),
		)
		header := "[" + name + "]"
		if artifactType != "" {
			header = "[" + artifactType + " — " + name + "]"
		}
		var content string
		if summary != "" {
			content = header + "\n" + summary + "\n\n" +
				string(body)
		} else {
			content = header + "\n" + string(body)
		}
		out = append(out, ParsedMessage{
			Role:          RoleAssistant,
			Content:       content,
			ContentLength: len(content),
			Timestamp:     ts,
		})
	}
	return out
}

func readAntigravityArtifactMeta(
	path string,
) (ts time.Time, summary, artifactType string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, "", ""
	}
	summary = gjson.GetBytes(data, "summary").Str
	artifactType = gjson.GetBytes(data, "artifactType").Str
	if s := gjson.GetBytes(data, "updatedAt").Str; s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			ts = t
		}
	}
	return ts, summary, artifactType
}

// decryptAntigravityCLITranscript attempts to decrypt a .pb file
// and returns a single assistant ParsedMessage holding the raw
// strings extracted from the plaintext. Returns ok=false when
// decryption fails or yields no usable text. Last-resort decode
// path: sidecar and history fallbacks take precedence; see the
// header of antigravity_crypto.go for the retention rationale.
func decryptAntigravityCLITranscript(
	path string,
) (ParsedMessage, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ParsedMessage{}, false
	}
	plain, err := decryptAntigravity(data)
	if err != nil || plain == nil {
		return ParsedMessage{}, false
	}
	fields, err := agProtoParse(plain)
	if err != nil || len(fields) == 0 {
		return ParsedMessage{}, false
	}
	strs := agProtoCollectStrings(fields, 40)
	if len(strs) == 0 {
		return ParsedMessage{}, false
	}
	body := strings.Join(strs, "\n\n---\n\n")
	header := "[Antigravity CLI: decrypted transcript preview]\n" +
		"(field schema unknown; strings extracted by wire walker)\n\n"
	content := header + body
	info, statErr := os.Stat(path)
	var ts time.Time
	if statErr == nil {
		ts = info.ModTime()
	}
	return ParsedMessage{
		Role:          RoleAssistant,
		Content:       content,
		ContentLength: len(content),
		Timestamp:     ts,
	}, true
}

// AntigravityCLIFileInfo returns a fake os.FileInfo whose size and
// mtime combine the session file with everything else the parser
// renders: the SQLite WAL sibling, the .trajectory.json sidecar,
// history.jsonl, cache/last_conversations.json, and the brain/<id> artifacts.
// History and the workspace cache stay here while legacy sync skip checks use
// this effective file info; provider hashes additionally scope tagged history
// rows and workspace values by conversation ID.
func AntigravityCLIFileInfo(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(filepath.Dir(path))
	companions := append(
		antigravityCLICompanionPaths(path),
		filepath.Join(root, "cache", "last_conversations.json"),
	)
	return antigravityCLICombinedFileInfo(
		info,
		companions...,
	), nil
}

func antigravityCLICompanionPaths(path string) []string {
	root := filepath.Dir(filepath.Dir(path))
	historyPath := filepath.Join(root, "history.jsonl")
	if base, ok := strings.CutSuffix(path, ".db"); ok {
		id := filepath.Base(base)
		// The trajectory sidecar and brain transcript are transcript sources
		// for .db sessions too, so their updates must change the fingerprint
		// even when the database files themselves are untouched. The -shm
		// index is left out because the parse's own read-only open rewrites
		// it; see sqliteDBJournalSuffixes.
		companions := []string{
			historyPath,
			path + "-wal",
			base + ".trajectory.json",
			antigravityBrainTranscriptPath(root, id),
		}
		return append(companions, antigravityBrainCompanions(
			filepath.Join(root, "brain", id),
		)...)
	}

	id := strings.TrimSuffix(filepath.Base(path), ".pb")
	companions := []string{
		historyPath,
		strings.TrimSuffix(path, ".pb") + ".trajectory.json",
		antigravityBrainTranscriptPath(root, id),
	}
	return append(companions, antigravityBrainCompanions(
		filepath.Join(root, "brain", id),
	)...)
}

// antigravityBrainCompanions lists the brain artifact files the
// parsers render as messages (brain/<id>/*.md plus their
// .metadata.json sidecars) so composite fingerprints change on
// brain-only adds, edits, and deletes.
func antigravityBrainCompanions(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".md") &&
			!strings.HasSuffix(name, ".md.metadata.json") {
			continue
		}
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

func antigravityCLICombinedFileInfo(
	base os.FileInfo, companions ...string,
) os.FileInfo {
	size := base.Size()
	mtime := base.ModTime().UnixNano()
	for _, p := range companions {
		info, err := os.Stat(p)
		if err != nil || !antigravityCompanionCounts(p, info) {
			continue
		}
		size += info.Size()
		if info.ModTime().UnixNano() > mtime {
			mtime = info.ModTime().UnixNano()
		}
	}
	return fakeFileInfo{
		name:  base.Name(),
		size:  size,
		mtime: mtime,
	}
}

// antigravityCompanionCounts drops a frame-less WAL companion: reading the
// database creates and deletes one, which must not look like a change.
func antigravityCompanionCounts(path string, info os.FileInfo) bool {
	return !strings.HasSuffix(path, "-wal") || SQLiteWALInfoHasFrames(info)
}

func antigravityCompositeHash(path string, companions ...string) (string, error) {
	return antigravityCompositeHashWithExtra(path, companions, nil)
}

func antigravityCompositeHashWithExtra(
	path string,
	companions []string,
	extra func(interface{ Write([]byte) (int, error) }) error,
) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("stat %s: source is a directory", path)
	}

	h := sha256.New()
	if err := addAntigravityFingerprintPart(h, "source", path, info); err != nil {
		return "", err
	}

	sort.Strings(companions)
	var prev string
	for _, companion := range companions {
		if companion == "" || companion == prev {
			continue
		}
		prev = companion
		info, err := os.Stat(companion)
		if err != nil || info.IsDir() ||
			!antigravityCompanionCounts(companion, info) {
			continue
		}
		if err := addAntigravityFingerprintPart(
			h,
			"companion",
			companion,
			info,
		); err != nil {
			continue
		}
	}
	if extra != nil {
		if err := extra(h); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func antigravityCLICompositeHash(ctx context.Context, path, id, workspace string) (string, error) {
	hash, err := antigravityCompositeHashWithExtra(
		path,
		antigravityCLIProviderCompanionPaths(path),
		func(h interface{ Write([]byte) (int, error) }) error {
			if err := addAntigravityCLIHistoryFingerprintPart(
				h,
				filepath.Join(filepath.Dir(filepath.Dir(path)), "history.jsonl"),
				strings.TrimPrefix(id, antigravityImplicitTag),
			); err != nil {
				return err
			}
			if workspace == "" {
				return nil
			}
			if _, err := fmt.Fprintf(h, "workspace\x00%d\x00", len(workspace)); err != nil {
				return err
			}
			if _, err := h.Write([]byte(workspace)); err != nil {
				return err
			}
			_, err := h.Write([]byte{0})
			return err
		},
	)
	if err != nil {
		return "", err
	}
	summaries := loadAntigravitySummaries(ctx, filepath.Dir(filepath.Dir(path)))
	return antigravityHashWithSummary(hash, summaries.fingerprintDigest(strings.TrimPrefix(id, antigravityImplicitTag))), nil
}

func antigravityCLIProviderCompanionPaths(path string) []string {
	historyPath := filepath.Join(filepath.Dir(filepath.Dir(path)), "history.jsonl")
	companions := antigravityCLICompanionPaths(path)
	filtered := companions[:0]
	for _, companion := range companions {
		if samePath(companion, historyPath) {
			continue
		}
		filtered = append(filtered, companion)
	}
	return filtered
}

func addAntigravityCLIHistoryFingerprintPart(
	h interface{ Write([]byte) (int, error) },
	historyPath string,
	id string,
) error {
	f, err := os.Open(historyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open %s: %w", historyPath, err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		cid := gjson.GetBytes(line, "conversationId").Str
		if cid != "" && cid != id {
			continue
		}
		label := "history"
		if cid == "" {
			// Untagged rows are used by the project fallback matcher, whose
			// source cannot be known from the row alone.
			label = "history-untagged"
		}
		if _, err := fmt.Fprintf(h, "%s\x00%d\x00", label, len(line)); err != nil {
			return err
		}
		if _, err := h.Write(line); err != nil {
			return err
		}
		if _, err := h.Write([]byte{0}); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan %s: %w", historyPath, err)
	}
	return nil
}

func addAntigravityFingerprintPart(
	h interface{ Write([]byte) (int, error) },
	label string,
	path string,
	info os.FileInfo,
) error {
	if _, err := fmt.Fprintf(
		h,
		"%s\x00%s\x00%d\x00%d\x00",
		label,
		path,
		info.Size(),
		info.ModTime().UnixNano(),
	); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash %s: %w", path, err)
	}
	if _, err := h.Write([]byte{0}); err != nil {
		return err
	}
	return nil
}

type antigravityFileStatKey struct {
	size  int64
	mtime int64
	ctime int64
	inode uint64
}

func statAntigravityCacheKey(path string) (key antigravityFileStatKey, exists, verified bool, err error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return antigravityFileStatKey{}, false, true, nil
	}
	if err != nil {
		return antigravityFileStatKey{}, false, false, err
	}
	if info.IsDir() {
		return antigravityFileStatKey{}, true, false, fmt.Errorf("%s is a directory", path)
	}
	ctime, ok := codexIndexChangeTime(path, info)
	if !ok {
		return antigravityFileStatKey{}, true, false, nil
	}
	inode, _ := sourceFileIdentityForPath(path, info)
	if inode == 0 {
		return antigravityFileStatKey{}, true, false, nil
	}
	return antigravityFileStatKey{
		size:  info.Size(),
		mtime: info.ModTime().UnixNano(),
		ctime: ctime,
		inode: inode,
	}, true, true, nil
}

type antigravityHistorySnapshot struct {
	key           antigravityFileStatKey
	readAt        time.Time
	exists        bool
	byID          map[string][32]byte
	workspaceByID map[string]string
	untagged      [32]byte
	hasUntagged   bool
}

var antigravityHistoryCache = struct {
	sync.Mutex
	entries map[string]antigravityHistorySnapshot
}{entries: make(map[string]antigravityHistorySnapshot)}

func loadAntigravityHistorySnapshot(path string) (antigravityHistorySnapshot, bool, error) {
	key, exists, verified, err := statAntigravityCacheKey(path)
	if err != nil || !verified {
		return antigravityHistorySnapshot{}, false, err
	}
	if !exists {
		antigravityHistoryCache.Lock()
		delete(antigravityHistoryCache.entries, path)
		antigravityHistoryCache.Unlock()
		return antigravityHistorySnapshot{exists: false}, true, nil
	}

	now := antigravitySummariesNow()
	antigravityHistoryCache.Lock()
	if prior, ok := antigravityHistoryCache.entries[path]; ok &&
		prior.exists && prior.key == key &&
		now.Sub(prior.readAt) < SQLiteContainerDigestVerifyInterval {
		antigravityHistoryCache.Unlock()
		return prior, true, nil
	}
	antigravityHistoryCache.Unlock()

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return antigravityHistorySnapshot{exists: false}, true, nil
		}
		return antigravityHistorySnapshot{}, false, err
	}
	defer f.Close()

	hashers := make(map[string]hash.Hash)
	workspaces := make(map[string]string)
	untaggedHasher := sha256.New()
	hasUntagged := false

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		cid := gjson.GetBytes(line, "conversationId").Str
		if cid == "" {
			hasUntagged = true
			_, _ = fmt.Fprintf(untaggedHasher, "history-untagged\x00%d\x00", len(line))
			_, _ = untaggedHasher.Write(line)
			_, _ = untaggedHasher.Write([]byte{0})
			continue
		}
		h := hashers[cid]
		if h == nil {
			h = sha256.New()
			hashers[cid] = h
		}
		_, _ = fmt.Fprintf(h, "history\x00%d\x00", len(line))
		_, _ = h.Write(line)
		_, _ = h.Write([]byte{0})
		if ws := gjson.GetBytes(line, "workspace").Str; ws != "" {
			workspaces[cid] = ws
		}
	}
	if err := sc.Err(); err != nil {
		return antigravityHistorySnapshot{}, false, err
	}

	byID := make(map[string][32]byte, len(hashers))
	for cid, h := range hashers {
		var sum [32]byte
		copy(sum[:], h.Sum(nil))
		byID[cid] = sum
	}
	snap := antigravityHistorySnapshot{
		key:           key,
		readAt:        now,
		exists:        true,
		byID:          byID,
		workspaceByID: workspaces,
		hasUntagged:   hasUntagged,
	}
	if hasUntagged {
		copy(snap.untagged[:], untaggedHasher.Sum(nil))
	}

	antigravityHistoryCache.Lock()
	if _, ok := antigravityHistoryCache.entries[path]; !ok && len(antigravityHistoryCache.entries) >= 16 {
		clear(antigravityHistoryCache.entries)
	}
	antigravityHistoryCache.entries[path] = snap
	antigravityHistoryCache.Unlock()
	return snap, true, nil
}

type antigravityLastConvSnapshot struct {
	key    antigravityFileStatKey
	readAt time.Time
	exists bool
	byID   map[string]string
}

var antigravityLastConvCache = struct {
	sync.Mutex
	entries map[string]antigravityLastConvSnapshot
}{entries: make(map[string]antigravityLastConvSnapshot)}

func loadAntigravityLastConversationsSnapshot(path string) (antigravityLastConvSnapshot, bool, error) {
	key, exists, verified, err := statAntigravityCacheKey(path)
	if err != nil || !verified {
		return antigravityLastConvSnapshot{}, false, err
	}
	if !exists {
		antigravityLastConvCache.Lock()
		delete(antigravityLastConvCache.entries, path)
		antigravityLastConvCache.Unlock()
		return antigravityLastConvSnapshot{exists: false}, true, nil
	}

	now := antigravitySummariesNow()
	antigravityLastConvCache.Lock()
	if prior, ok := antigravityLastConvCache.entries[path]; ok &&
		prior.exists && prior.key == key &&
		now.Sub(prior.readAt) < SQLiteContainerDigestVerifyInterval {
		antigravityLastConvCache.Unlock()
		return prior, true, nil
	}
	antigravityLastConvCache.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return antigravityLastConvSnapshot{exists: false}, true, nil
		}
		return antigravityLastConvSnapshot{}, false, err
	}
	byID := make(map[string]string)
	root := gjson.ParseBytes(raw)
	if root.IsObject() {
		root.ForEach(func(workspace, conversationID gjson.Result) bool {
			id := strings.TrimSpace(conversationID.String())
			ws := strings.TrimSpace(workspace.String())
			if id != "" && ws != "" {
				if _, exists := byID[id]; !exists {
					byID[id] = ws
				}
			}
			return true
		})
	}
	snap := antigravityLastConvSnapshot{
		key:    key,
		readAt: now,
		exists: true,
		byID:   byID,
	}

	antigravityLastConvCache.Lock()
	if _, ok := antigravityLastConvCache.entries[path]; !ok && len(antigravityLastConvCache.entries) >= 16 {
		clear(antigravityLastConvCache.entries)
	}
	antigravityLastConvCache.entries[path] = snap
	antigravityLastConvCache.Unlock()
	return snap, true, nil
}

// antigravityCLIMultiFileStatHash computes a per-conversation freshness digest
// without reading the conversation's main .db/.pb bytes. Shared root files
// (history.jsonl, cache/last_conversations.json, conversation_summaries.db)
// are projected onto this conversation's own slice through bounded per-root
// caches, so an unrelated conversation's turn does not invalidate other
// sessions' stat digests. Returns 0 when any input cannot be safely verified.
func antigravityCLIMultiFileStatHash(path string) uint64 {
	clean := filepath.Clean(path)
	root := filepath.Dir(filepath.Dir(clean))
	rawID, ok := antigravityCLISessionIDForPath(root, clean)
	if !ok {
		return 0
	}
	id := strings.TrimPrefix(rawID, antigravityImplicitTag)

	srcKey, srcExists, srcVerified, err := statAntigravityCacheKey(clean)
	if err != nil || !srcExists || !srcVerified {
		return 0
	}

	historySnap, historyVerified, err := loadAntigravityHistorySnapshot(
		filepath.Join(root, "history.jsonl"),
	)
	if err != nil || !historyVerified {
		return 0
	}
	lastConvSnap, lastConvVerified, err := loadAntigravityLastConversationsSnapshot(
		filepath.Join(root, "cache", "last_conversations.json"),
	)
	if err != nil || !lastConvVerified {
		return 0
	}
	summaries := loadAntigravitySummaries(context.Background(), root)
	if summaries.err != nil {
		return 0
	}

	h := fnv.New64a()
	// Domain separator 0xA6 is dedicated to antigravity-cli stat digests.
	_, _ = h.Write([]byte{0xA6})
	writeStatKey := func(label, itemPath string, k antigravityFileStatKey) {
		var buf [32]byte
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00%s\x00", label, len(itemPath), itemPath)
		binary.LittleEndian.PutUint64(buf[:8], uint64(k.size))
		binary.LittleEndian.PutUint64(buf[8:16], uint64(k.mtime))
		binary.LittleEndian.PutUint64(buf[16:24], uint64(k.ctime))
		binary.LittleEndian.PutUint64(buf[24:32], k.inode)
		_, _ = h.Write(buf[:])
	}
	writeStatKey("source", clean, srcKey)

	companions := antigravityCLIProviderCompanionPaths(clean)
	sort.Strings(companions)
	var prev string
	for _, companion := range companions {
		if companion == "" || companion == prev {
			continue
		}
		prev = companion
		info, statErr := os.Stat(companion)
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return 0
		}
		if info.IsDir() || !antigravityCompanionCounts(companion, info) {
			continue
		}
		ctime, verified := codexIndexChangeTime(companion, info)
		if !verified {
			return 0
		}
		inode, _ := sourceFileIdentityForPath(companion, info)
		if inode == 0 {
			return 0
		}
		writeStatKey("companion", companion, antigravityFileStatKey{
			size:  info.Size(),
			mtime: info.ModTime().UnixNano(),
			ctime: ctime,
			inode: inode,
		})
	}

	if historySnap.exists {
		_, _ = h.Write([]byte{1})
		if taggedSum, hasTagged := historySnap.byID[id]; hasTagged {
			_, _ = h.Write([]byte{1})
			_, _ = h.Write(taggedSum[:])
		} else {
			_, _ = h.Write([]byte{0})
		}
		if historySnap.hasUntagged {
			_, _ = h.Write([]byte{1})
			_, _ = h.Write(historySnap.untagged[:])
		} else {
			_, _ = h.Write([]byte{0})
		}
	} else {
		_, _ = h.Write([]byte{0})
	}

	// Match buildAntigravityCLIProjectMap precedence:
	// history.jsonl -> overridden by cache/last_conversations.json -> fallback to summaries.
	workspace := historySnap.workspaceByID[id]
	if ws, ok := lastConvSnap.byID[id]; ok && ws != "" {
		workspace = ws
	}
	if workspace == "" {
		workspace = summaries.byID[id].workspace
	}
	_, _ = fmt.Fprintf(h, "workspace\x00%d\x00%s\x00", len(workspace), workspace)
	summaryDigest := summaries.fingerprintDigest(id)
	_, _ = fmt.Fprintf(h, "summary\x00%d\x00%s\x00", len(summaryDigest), summaryDigest)

	sum := h.Sum64()
	if sum == 0 {
		return 1
	}
	return sum
}

type fakeFileInfo struct {
	name  string
	size  int64
	mtime int64
}

func (f fakeFileInfo) Name() string      { return f.name }
func (f fakeFileInfo) Size() int64       { return f.size }
func (f fakeFileInfo) Mode() os.FileMode { return 0 }
func (f fakeFileInfo) ModTime() time.Time {
	return time.Unix(0, f.mtime)
}
func (f fakeFileInfo) IsDir() bool { return false }
func (f fakeFileInfo) Sys() any    { return nil }

// The following agy* structs represent the decrypted trajectory schema generated by agy-reader.
// Note: These structs use the "agy" prefix to name them after the consumer tool (agy-reader),
// not the underlying Antigravity protocol formats.
//
// SCHEMA STABILITY & POLICY:
// The schema is daemon-defined and has historically drifted (e.g., CombinedOutput/ActionResult shapes).
// We parse this trajectory JSON on a best-effort basis. If the JSON contains unknown step types,
// they are silently ignored/skipped in the switch statements of the parser.
type agyTrajectory struct {
	TrajectoryID      string                 `json:"trajectoryId"`
	CascadeID         string                 `json:"cascadeId"`
	Steps             []agyStep              `json:"steps"`
	GeneratorMetadata []agyGeneratorMetadata `json:"generatorMetadata"`
	AgyReader         jsontext.Value         `json:"agyReader"`
}

type agyReaderMetadata struct {
	ParentCascadeID string `json:"parentCascadeId"`
}

// agyGeneratorMetadata records one model generation: the trajectory
// step indices it produced and the chat-model accounting for the call.
// Empirically (26 real sidecars / 1839 generations at the time of
// writing) stepIndices[0] is always a PLANNER_RESPONSE step and no
// planner step is claimed by two generations.
type agyGeneratorMetadata struct {
	StepIndices []int         `json:"stepIndices"`
	ChatModel   *agyChatModel `json:"chatModel"`
}

type agyChatModel struct {
	Model             string                `json:"model"`
	Usage             *agyChatModelUsage    `json:"usage"`
	ChatStartMetadata *agyChatStartMetadata `json:"chatStartMetadata"`
}

type agyChatStartMetadata struct {
	CreatedAt string `json:"createdAt"`
}

// agyChatModelUsage carries the daemon's own token accounting for one
// generation. Empirically OutputTokens already INCLUDES
// ThinkingOutputTokens, so reasoning must NOT be re-folded into output
// (unlike the .db gen_metadata path, which splits candidates and
// thoughts Gemini-style). responseOutputTokens is deliberately
// omitted: it is derivable (output - thinking) and unused.
// chatModel.retryInfos[] per-attempt usage is intentionally not
// summed - an accepted undercount on retried generations.
type agyChatModelUsage struct {
	Model                string        `json:"model"`
	InputTokens          agyTokenCount `json:"inputTokens"`
	OutputTokens         agyTokenCount `json:"outputTokens"`
	ThinkingOutputTokens agyTokenCount `json:"thinkingOutputTokens"`
	CacheReadTokens      agyTokenCount `json:"cacheReadTokens"`
}

// agyTokenCount decodes a token count the daemon serializes as a JSON
// string ("19733"), tolerating bare numbers as well. Garbage, null, or
// empty values decode to 0 WITHOUT returning an error: the sidecar is
// untrusted structured input (see the trust-posture note above), and
// an unmarshal error here would fail the whole trajectory decode and
// destroy the transcript.
type agyTokenCount int

func (c *agyTokenCount) UnmarshalJSON(data []byte) error {
	*c = 0
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		return nil
	}
	if unquoted, err := strconv.Unquote(s); err == nil {
		s = unquoted
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n < 0 {
		// Negative counts are garbage too: emitting them would
		// subtract from session and daily usage totals.
		return nil //nolint:nilerr // Malformed optional token counts do not invalidate the transcript.
	}
	*c = agyTokenCount(n)
	return nil
}

type agyStep struct {
	Type     string          `json:"type"`
	Status   string          `json:"status"`
	Metadata agyStepMetadata `json:"metadata"`

	UserInput       *agyUserInput       `json:"userInput"`
	PlannerResponse *agyPlannerResponse `json:"plannerResponse"`
	RunCommand      *agyRunCommand      `json:"runCommand"`
	ViewFile        *agyViewFile        `json:"viewFile"`
	CodeAction      *agyCodeAction      `json:"codeAction"`
	GrepSearch      *agyGrepSearch      `json:"grepSearch"`
	ErrorMessage    *agyErrorMessage    `json:"errorMessage"`
	SystemMessage   *agySystemMessage   `json:"systemMessage"`
	Checkpoint      *agyCheckpoint      `json:"checkpoint"`
	ListDirectory   *agyListDirectory   `json:"listDirectory"`
}

type agyStepMetadata struct {
	CreatedAt   string `json:"createdAt"`
	ExecutionID string `json:"executionId"`
}

type agyUserInput struct {
	UserResponse string `json:"userResponse"`
}

type agyPlannerResponse struct {
	Thinking  string        `json:"thinking"`
	Response  string        `json:"response"`
	ToolCalls []agyToolCall `json:"toolCalls"`
}

type agyToolCall struct {
	Name          string `json:"name"`
	ArgumentsJSON string `json:"argumentsJson"`
	ID            string `json:"id"`
}

type agyRunCommand struct {
	CommandLine         string         `json:"commandLine"`
	ProposedCommandLine string         `json:"proposedCommandLine"`
	Cwd                 string         `json:"cwd"`
	ExitCode            *int           `json:"exitCode"`
	CombinedOutput      jsontext.Value `json:"combinedOutput"`
}

func (rc *agyRunCommand) CombinedOutputString() string {
	if rc == nil || len(rc.CombinedOutput) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(rc.CombinedOutput, &s); err == nil {
		return s
	}
	var obj map[string]jsontext.Value
	if err := json.Unmarshal(rc.CombinedOutput, &obj); err == nil {
		parts := make([]string, 0, 4)
		for _, key := range []string{"stdout", "stderr", "output", "text", "full"} {
			if raw, ok := obj[key]; ok {
				var v string
				if json.Unmarshal(raw, &v) == nil && v != "" {
					parts = append(parts, v)
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return string(rc.CombinedOutput)
}

type agyViewFile struct {
	AbsolutePathURI string `json:"absolutePathUri"`
	StartLine       int    `json:"startLine"`
	EndLine         int    `json:"endLine"`
	Content         string `json:"content"`
}

type agyCodeAction struct {
	Description  string         `json:"description"`
	ActionSpec   jsontext.Value `json:"actionSpec"`
	ActionResult jsontext.Value `json:"actionResult"`
}

type agyCodeActionResult struct {
	Edit *agyCodeActionEdit `json:"edit"`
}

type agyCodeActionEdit struct {
	Diff *agyCodeActionDiff `json:"diff"`
}

type agyCodeActionDiff struct {
	UnifiedDiff *agyCodeActionUD `json:"unifiedDiff"`
}

type agyCodeActionUD struct {
	Lines []agyCodeActionDiffLine `json:"lines"`
}

type agyCodeActionDiffLine struct {
	Text string `json:"text"`
	Type string `json:"type"`
}

func (ca *agyCodeAction) FormattedDiff() string {
	if ca == nil || len(ca.ActionResult) == 0 {
		return ""
	}
	var res agyCodeActionResult
	if err := json.Unmarshal(ca.ActionResult, &res); err != nil {
		return ""
	}
	if res.Edit == nil || res.Edit.Diff == nil || res.Edit.Diff.UnifiedDiff == nil {
		return ""
	}
	lines := res.Edit.Diff.UnifiedDiff.Lines
	if len(lines) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("```diff\n")
	for _, line := range lines {
		switch line.Type {
		case "UNIFIED_DIFF_LINE_TYPE_INSERT":
			sb.WriteString("+" + line.Text + "\n")
		case "UNIFIED_DIFF_LINE_TYPE_DELETE":
			sb.WriteString("-" + line.Text + "\n")
		default:
			sb.WriteString(" " + line.Text + "\n")
		}
	}
	sb.WriteString("```")
	return sb.String()
}

type agyGrepSearch struct {
	SearchPathURI string `json:"searchPathUri"`
	Query         string `json:"query"`
}

type agyErrorMessage struct {
	Error agyErrorMessageError `json:"error"`
}

type agyErrorMessageError struct {
	UserErrorMessage  string `json:"userErrorMessage"`
	ModelErrorMessage string `json:"modelErrorMessage"`
}

type agySystemMessage struct {
	Message string `json:"message"`
}

type agyCheckpoint struct {
	UserRequests   []string `json:"userRequests"`
	SessionSummary string   `json:"sessionSummary"`
}

type agyListDirectory struct {
	DirectoryPathURI string `json:"directoryPathUri"`
}

func parseTrajectoryTime(ts string) time.Time {
	if ts == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t
	}
	return time.Time{}
}

func agyToolDetail(name, inputJSON string) string {
	if !strings.HasPrefix(strings.TrimSpace(inputJSON), "{") {
		return name
	}
	var input map[string]jsontext.Value
	if err := json.Unmarshal([]byte(inputJSON), &input); err != nil {
		return name
	}
	getString := func(keys ...string) string {
		for _, k := range keys {
			v, ok := input[k]
			if !ok {
				continue
			}
			var s string
			if err := json.Unmarshal(v, &s); err == nil {
				if t := strings.TrimSpace(s); t != "" {
					return t
				}
			}
		}
		return ""
	}
	switch name {
	case "view_file":
		if p := getString("AbsolutePathURI", "AbsolutePath", "path"); p != "" {
			p = strings.TrimPrefix(p, "file://")
			return filepath.Base(p)
		}
	case "write_to_file", "replace_file_content", "multi_replace_file_content":
		if p := getString("TargetFile", "file_path", "path"); p != "" {
			return filepath.Base(p)
		}
	case "invoke_subagent", "define_subagent":
		if p := getString("name", "TypeName"); p != "" {
			return p
		}
	case "send_message":
		if p := getString("Recipient"); p != "" {
			return "to " + p
		}
	case "manage_task":
		if action := getString("Action"); action != "" {
			if id := getString("TaskId"); id != "" {
				return action + " " + id
			}
			return action
		}
	case "search_web":
		if q := getString("query"); q != "" {
			return q
		}
	case "read_url_content":
		if u := getString("Url"); u != "" {
			return u
		}
	case "generate_image":
		if n := getString("ImageName"); n != "" {
			return n
		}
	case "ask_question":
		if s := getString("toolSummary"); s != "" {
			return s
		}
	case "schedule":
		if p := getString("Prompt"); p != "" {
			return p
		}
	}
	return name
}

// agyTrajectoryParseResult is the decoded output of one trajectory
// sidecar: the transcript messages, the raw step count (used by
// callers to compare coverage against other decode sources for the
// same session), and the usage events extracted from
// generatorMetadata.
type agyTrajectoryParseResult struct {
	messages        []ParsedMessage
	rawSteps        int
	usageEvents     []ParsedUsageEvent
	parentCascadeID string
}

func parseAgyReaderParentCascadeID(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	var metadata agyReaderMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return ""
	}
	return canonicalAgyCascadeID(metadata.ParentCascadeID)
}

func canonicalAgyCascadeID(value string) string {
	if len(value) != 36 {
		return ""
	}
	for i := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if value[i] != '-' {
				return ""
			}
			continue
		}
		c := value[i]
		if (c < '0' || c > '9') &&
			(c < 'a' || c > 'f') &&
			(c < 'A' || c > 'F') {
			return ""
		}
	}
	return strings.ToLower(value)
}

// parseAntigravityCLITrajectory reads a <uuid>.trajectory.json sidecar
// produced out-of-process by agy-reader and returns the decoded
// transcript as ParsedMessages. When the source database supplied executor
// ranges, they qualify sidecar generation models using the same rules as the
// SQLite gen_metadata path.
//
// Trust posture (see SECURITY.md, "Imports and new readers" row of the
// Trust boundaries table): the sidecar is treated as untrusted
// structured input — same posture as any other agent session file.
// The read is size-capped (maxTrajectorySidecarBytes) and unknown step
// types are silently skipped further down. No content from the sidecar
// is executed or echoed back over any outbound channel.
// antigravityTrajectoryToolResultStatus maps a trajectory sidecar step's type,
// status, and command exit code onto the normalized ParsedToolResult status.
func antigravityTrajectoryToolResultStatus(step agyStep, resultText string) string {
	if step.Type == "CORTEX_STEP_TYPE_ERROR_MESSAGE" {
		return "errored"
	}
	category := ""
	if step.Type == "CORTEX_STEP_TYPE_RUN_COMMAND" {
		category = "Bash"
		if step.RunCommand != nil && step.RunCommand.ExitCode != nil && *step.RunCommand.ExitCode != 0 {
			return "errored"
		}
	}
	return antigravityBrainToolResultStatus(step.Status, category, resultText)
}

func parseAntigravityCLITrajectory(
	ctx context.Context,
	trajectoryPath string,
	executors []antigravityExecutorMetadata,
) (agyTrajectoryParseResult, error) {
	f, err := os.Open(trajectoryPath)
	if err != nil {
		return agyTrajectoryParseResult{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxTrajectorySidecarBytes+1))
	if err != nil {
		return agyTrajectoryParseResult{}, err
	}
	if int64(len(data)) > maxTrajectorySidecarBytes {
		return agyTrajectoryParseResult{}, fmt.Errorf(
			"trajectory sidecar %s exceeds %d-byte cap",
			trajectoryPath, maxTrajectorySidecarBytes,
		)
	}
	var traj agyTrajectory
	if err := json.Unmarshal(data, &traj); err != nil {
		return agyTrajectoryParseResult{}, err
	}

	var msgs []ParsedMessage
	// plannerMsgIdx maps a PLANNER_RESPONSE step index to the index of
	// the assistant message it produced in msgs, so generatorMetadata
	// usage can be attributed to the right message.
	plannerMsgIdx := make(map[int]int)

	var pendingResults []ParsedToolResult
	var pendingResultsTime time.Time

	flushPendingResults := func() {
		if len(pendingResults) == 0 {
			return
		}
		// NOTE: We emit a synthetic User message with empty content containing these tool results.
		// This relies on the sync engine's internal contract (specifically pairToolResults and
		// pairAndFilter in engine_session_convert.go) which matches tool results to tool calls by ToolUseID,
		// and then filters out empty-content synthetic User messages from final display.
		// Future maintainers: do not "clean up" this empty message behavior as it is critical
		// for correct UI rendering.
		msgs = append(msgs, ParsedMessage{
			Role:        RoleUser,
			Content:     "",
			Timestamp:   pendingResultsTime,
			ToolResults: pendingResults,
		})
		pendingResults = nil
	}

	for stepIdx, step := range traj.Steps {
		stepTime := parseTrajectoryTime(step.Metadata.CreatedAt)

		switch step.Type {
		case "CORTEX_STEP_TYPE_USER_INPUT":
			flushPendingResults()
			if step.UserInput == nil {
				continue
			}
			msgs = append(msgs, ParsedMessage{
				Role:          RoleUser,
				Content:       step.UserInput.UserResponse,
				ContentLength: len(step.UserInput.UserResponse),
				Timestamp:     stepTime,
			})

		case "CORTEX_STEP_TYPE_PLANNER_RESPONSE":
			flushPendingResults()
			if step.PlannerResponse == nil {
				continue
			}
			pr := step.PlannerResponse
			var toolCalls []ParsedToolCall
			var toolHeaders []string

			for _, tc := range pr.ToolCalls {
				cat := NormalizeToolCategory(tc.Name)
				detail := agyToolDetail(tc.Name, tc.ArgumentsJSON)
				header := formatToolHeader(cat, detail)
				toolHeaders = append(toolHeaders, header)

				toolCalls = append(toolCalls, ParsedToolCall{
					ToolUseID: tc.ID,
					ToolName:  tc.Name,
					Category:  cat,
					InputJSON: tc.ArgumentsJSON,
					SkillName: inferToolSkillName(ctx, tc.Name, tc.ArgumentsJSON),
				})
			}

			content := pr.Response
			if content == "" && len(toolHeaders) > 0 {
				content = strings.Join(toolHeaders, "\n")
				for i := range toolCalls {
					toolCalls[i].Rendering = toolHeaders[i]
				}
			}

			msg := ParsedMessage{
				Role:          RoleAssistant,
				Content:       content,
				ContentLength: len(content),
				Timestamp:     stepTime,
				ToolCalls:     toolCalls,
				HasToolUse:    len(toolCalls) > 0,
			}
			if pr.Thinking != "" {
				msg.ThinkingText = pr.Thinking
				msg.HasThinking = true
			}
			msgs = append(msgs, msg)
			plannerMsgIdx[stepIdx] = len(msgs) - 1

		case "CORTEX_STEP_TYPE_RUN_COMMAND",
			"CORTEX_STEP_TYPE_VIEW_FILE",
			"CORTEX_STEP_TYPE_CODE_ACTION",
			"CORTEX_STEP_TYPE_GREP_SEARCH",
			"CORTEX_STEP_TYPE_LIST_DIRECTORY",
			"CORTEX_STEP_TYPE_ERROR_MESSAGE":

			tuid := step.Metadata.ExecutionID
			if tuid == "" {
				continue
			}

			var resultText string
			switch step.Type {
			case "CORTEX_STEP_TYPE_RUN_COMMAND":
				if step.RunCommand != nil {
					resultText = step.RunCommand.CombinedOutputString()
				}
			case "CORTEX_STEP_TYPE_VIEW_FILE":
				if step.ViewFile != nil {
					resultText = step.ViewFile.Content
				}
			case "CORTEX_STEP_TYPE_CODE_ACTION":
				if step.CodeAction != nil {
					diff := step.CodeAction.FormattedDiff()
					if diff != "" {
						resultText = diff
					} else {
						var actRes string
						if len(step.CodeAction.ActionResult) > 0 {
							if err := json.Unmarshal(step.CodeAction.ActionResult, &actRes); err == nil {
								resultText = actRes
							} else {
								resultText = string(step.CodeAction.ActionResult)
							}
						}
					}
				}
			case "CORTEX_STEP_TYPE_GREP_SEARCH":
				if step.GrepSearch != nil {
					resultText = fmt.Sprintf("Search for query %q in path %s", step.GrepSearch.Query, step.GrepSearch.SearchPathURI)
				}
			case "CORTEX_STEP_TYPE_LIST_DIRECTORY":
				if step.ListDirectory != nil {
					resultText = "List directory: " + step.ListDirectory.DirectoryPathURI
				}
			case "CORTEX_STEP_TYPE_ERROR_MESSAGE":
				if step.ErrorMessage != nil {
					em := step.ErrorMessage
					if em.Error.UserErrorMessage != "" {
						resultText = em.Error.UserErrorMessage
					}
					if em.Error.ModelErrorMessage != "" {
						if resultText != "" {
							resultText += "\n"
						}
						resultText += "Model Error: " + em.Error.ModelErrorMessage
					}
				}
			}

			resJSON, _ := json.Marshal(resultText)
			pendingResults = append(pendingResults, ParsedToolResult{
				ToolUseID:     tuid,
				Source:        "tool_result",
				ContentRaw:    string(resJSON),
				ContentLength: len(resultText),
				Status:        antigravityTrajectoryToolResultStatus(step, resultText),
			})
			if pendingResultsTime.IsZero() || stepTime.After(pendingResultsTime) {
				pendingResultsTime = stepTime
			}

		case "CORTEX_STEP_TYPE_SYSTEM_MESSAGE":
			flushPendingResults()
			if step.SystemMessage == nil {
				continue
			}
			msgs = append(msgs, ParsedMessage{
				Role:          RoleUser,
				IsSystem:      true,
				Content:       step.SystemMessage.Message,
				ContentLength: len(step.SystemMessage.Message),
				Timestamp:     stepTime,
			})

		case "CORTEX_STEP_TYPE_CHECKPOINT":
			flushPendingResults()
			if step.Checkpoint == nil {
				continue
			}
			cp := step.Checkpoint
			var parts []string
			if len(cp.UserRequests) > 0 {
				parts = append(parts, "User Requests: "+strings.Join(cp.UserRequests, ", "))
			}
			if cp.SessionSummary != "" {
				parts = append(parts, cp.SessionSummary)
			}
			if len(parts) > 0 {
				content := "[Checkpoint]\n" + strings.Join(parts, "\n")
				msgs = append(msgs, ParsedMessage{
					Role:          RoleUser,
					IsSystem:      true,
					Content:       content,
					ContentLength: len(content),
					Timestamp:     stepTime,
				})
			}
		}
	}

	flushPendingResults()
	return agyTrajectoryParseResult{
		messages: msgs,
		rawSteps: len(traj.Steps),
		usageEvents: extractAgyGeneratorUsage(
			traj, plannerMsgIdx, msgs, executors,
		),
		parentCascadeID: parseAgyReaderParentCascadeID(traj.AgyReader),
	}, nil
}

// extractAgyGeneratorUsage turns trajectory generatorMetadata entries
// into usage events and attributes each generation's tokens to the
// planner message it produced (the first stepIndices entry that maps
// to a PLANNER_RESPONSE message; empirically always stepIndices[0]).
//
// Per-message attribution sets Model, ContextTokens (input +
// cacheRead, the full context window, matching the Claude parser's
// semantics), and OutputTokens, but deliberately never sets
// msg.TokenUsage raw JSON: the usage analytics count message rows with
// a non-empty token_usage and that would double-count against the
// emitted usage_events (the .db gen_metadata path leaves it empty for
// the same reason).
//
// MessageOrdinal is left nil: ordinals are reassigned after the
// timestamp re-sort and brain-doc merge in
// ParseAntigravityCLISessionWithStatus, so any ordinal computed here
// would be wrong. A generation's maximum step index selects the covering
// executor range, matching SQLite gen_metadata attribution. Cost fields stay
// zero/empty - MODEL_PLACEHOLDER_* models are unpriced.
func extractAgyGeneratorUsage(
	traj agyTrajectory,
	plannerMsgIdx map[int]int,
	msgs []ParsedMessage,
	executors []antigravityExecutorMetadata,
) []ParsedUsageEvent {
	var events []ParsedUsageEvent
	for _, gen := range traj.GeneratorMetadata {
		if gen.ChatModel == nil || gen.ChatModel.Usage == nil {
			continue
		}
		usage := gen.ChatModel.Usage
		input := int(usage.InputTokens)
		output := int(usage.OutputTokens)
		thinking := int(usage.ThinkingOutputTokens)
		cacheRead := int(usage.CacheReadTokens)
		if input == 0 && output == 0 && cacheRead == 0 {
			// Empty usage:{} marks a failed/retried generation.
			continue
		}

		// Keep MODEL_PLACEHOLDER_* verbatim: it is lossless and
		// groupable in the Usage view. The Model field is data.
		model := gen.ChatModel.Model
		if model == "" {
			model = usage.Model
		}
		executorModel := ""
		if stepIndex, ok := maxAntigravityStepIndex(gen.StepIndices); ok {
			executorModel = executorModelForStep(executors, stepIndex)
		}
		var effort string
		model, effort = resolveAntigravityModel("", model, executorModel)

		// Find the planner message this generation produced.
		var targetMsg *ParsedMessage
		fallbackStep := -1
		for _, si := range gen.StepIndices {
			k, ok := plannerMsgIdx[si]
			if !ok || k < 0 || k >= len(msgs) {
				continue
			}
			targetMsg = &msgs[k]
			fallbackStep = si
			break
		}

		var occurred time.Time
		if gen.ChatModel.ChatStartMetadata != nil {
			occurred = parseTrajectoryTime(
				gen.ChatModel.ChatStartMetadata.CreatedAt,
			)
		}
		if occurred.IsZero() &&
			fallbackStep >= 0 && fallbackStep < len(traj.Steps) {
			occurred = parseTrajectoryTime(
				traj.Steps[fallbackStep].Metadata.CreatedAt,
			)
		}
		var occurredAt string
		if !occurred.IsZero() {
			occurredAt = occurred.Format(time.RFC3339Nano)
		}

		// Attribute tokens to the planner message unless another
		// generation already claimed it (should not happen: no planner
		// step is claimed by two generations in observed sidecars).
		// Either way the usage event below is still emitted.
		if targetMsg != nil &&
			!targetMsg.HasContextTokens &&
			!targetMsg.HasOutputTokens {
			if model != "" {
				targetMsg.Model = model
			}
			if effort != "" {
				targetMsg.ReasoningEffort = effort
			}
			targetMsg.ContextTokens = input + cacheRead
			targetMsg.OutputTokens = output
			targetMsg.HasContextTokens = input+cacheRead > 0
			targetMsg.HasOutputTokens = output > 0
		}

		// OutputTokens already includes thinking (empirical invariant)
		// so reasoning is NOT re-folded into output here.
		events = append(events, ParsedUsageEvent{
			Source:               "sidecar",
			Model:                model,
			InputTokens:          input,
			OutputTokens:         output,
			ReasoningTokens:      thinking,
			CacheReadInputTokens: cacheRead,
			OccurredAt:           occurredAt,
		})
	}
	return events
}
