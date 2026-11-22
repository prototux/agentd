package event

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Summarize gives the short, one-line description of a tool call that tool_end.summary carries:
// the command, path, pattern or URL the tool acted on.
func Summarize(tool string, input map[string]any) string {
	str := func(keys ...string) string {
		for _, k := range keys {
			if s, ok := input[k].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	var s string
	switch strings.ToLower(tool) {
	case "bash", "shell":
		s = str("command")
	case "read", "write", "edit", "multiedit", "notebookedit":
		s = str("file_path", "path", "notebook_path")
	case "grep", "glob", "find", "ls":
		s = str("pattern", "path")
		if p := str("path"); p != "" && s != p {
			s += " in " + p
		}
	case "webfetch":
		s = str("url")
	case "websearch":
		s = str("query")
	case "task", "agent":
		s = str("description", "prompt")
	case "taskcreate":
		s = str("subject", "description")
	case "taskupdate":
		s = strings.TrimSpace(fmt.Sprint(input["taskId"]) + " " + str("status"))
	case "askuserquestion":
		if qs, ok := input["questions"].([]any); ok && len(qs) > 0 {
			if q, ok := qs[0].(map[string]any); ok {
				s, _ = q["question"].(string)
			}
		}
	}
	if s == "" {
		s = str("description", "command", "file_path", "path", "pattern", "url", "query", "prompt", "subject")
	}
	if s == "" {
		return tool
	}
	return Truncate(OneLine(s), 80)
}

// OneLine collapses whitespace runs (newlines included) into single spaces.
func OneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// Truncate cuts s to at most n runes, ending with "..." when it was cut.
func Truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	if n <= 3 {
		return string(r[:n])
	}
	return string(r[:n-3]) + "..."
}
