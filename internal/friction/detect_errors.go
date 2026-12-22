package friction

import "strings"

// DetectErrors emits one signal per failed tool message that is not
// expected noise. It adapts jilog's detect_errors (detectors.rs:205-269):
// the caller sets Failed and Text from the archived tool call instead of
// passing a {"error","success"} JSON envelope, and Text is the error
// message.
func DetectErrors(msgs []Message, subjectID string) []Signal {
	var out []Signal
	for _, m := range msgs {
		if m.Role != "tool" || !m.Failed {
			continue
		}
		toolName := m.ToolName
		if toolName == "" {
			toolName = "unknown"
		}
		noiseName := m.NoiseName
		if noiseName == "" {
			noiseName = toolName
		}
		text := m.Text
		if noiseName == "bash" {
			text = unwrapBashErrorEnvelope(text)
		}
		if isExpectedNoise(noiseName, text) {
			continue
		}
		out = append(out, Signal{
			Kind:        KindError,
			SubjectID:   subjectID,
			SubjectKind: SubjectSession,
			Detector:    DetectorError,
			Text:        text,
			ToolName:    toolName,
			Ordinal:     new(m.Ordinal),
			CallIndex:   new(m.CallIndex),
			OccurredAt:  m.Timestamp,
		})
	}
	return out
}

// unwrapBashErrorEnvelope strips harness-authored command metadata wrappers
// (such as truncation notices, timestamps/durations, and "Command exited with
// code N.\n\nCommand output:") so error titles and fingerprints reflect the
// actual command diagnostic rather than volatile or identical boilerplate.
func unwrapBashErrorEnvelope(text string) string {
	const (
		truncPrefix        = "The tool's output was truncated due to being too long."
		previewMarker      = "Here is a preview with the middle of the output truncated:"
		shortPreviewMarker = "Here is a preview:"
		outputMarker       = "Command output:"
	)
	rest := strings.TrimSpace(text)
	if strings.HasPrefix(rest, truncPrefix) {
		for _, marker := range []string{previewMarker, shortPreviewMarker} {
			if _, after, ok := strings.Cut(rest, marker); ok {
				rest = strings.TrimSpace(after)
				break
			}
		}
	}

	// Consume leading harness metadata lines before the status/output block.
	header := rest
	for {
		line, after, hasNL := strings.Cut(header, "\n")
		trimmedLine := strings.TrimSpace(line)
		if trimmedLine == "" ||
			strings.HasPrefix(trimmedLine, "Created At:") ||
			strings.HasPrefix(trimmedLine, "Completed At:") ||
			strings.HasPrefix(trimmedLine, "Duration:") {
			if !hasNL {
				break
			}
			header = after
			continue
		}
		break
	}

	firstLine, afterFirst, hasNL := strings.Cut(header, "\n")
	statusLine := strings.TrimSpace(firstLine)
	if !isCommandStatusLine(statusLine) {
		return text
	}
	if !hasNL {
		return statusLine
	}
	afterStatus := strings.TrimLeft(afterFirst, "\r\n")
	if afterOutput, ok := strings.CutPrefix(afterStatus, outputMarker); ok {
		body := strings.TrimSpace(afterOutput)
		if body != "" {
			return body
		}
		return statusLine
	}
	return text
}

func isCommandStatusLine(line string) bool {
	if strings.HasPrefix(line, "Command exited with code ") && strings.HasSuffix(line, ".") {
		return true
	}
	return line == "Command was terminated by signal or canceled."
}
