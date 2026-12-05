//go:build yijie_skill_live && darwin

package skillmarket

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/codex"
)

type skillAuditCase struct {
	ID, Resource, Prompt string
	RequiredHeadings     []string
	Explicit             bool
}

type visibilitySample struct {
	Stage                     string
	InstallationState         string
	EffectiveEnabled          bool
	MarketplaceRuntimeVisible bool
	EnabledInDiscovery        bool
}

type skillToolRead struct {
	CallID                               string
	Tool                                 string
	Resource                             string
	CallLine, OutputLine                 int
	CommandSHA256, OutputSHA256          string
	ObservedHeadings                     []string
	Command                              string `json:",omitempty"`
	InstallDirInCall, InstallDirInOutput bool
	PermissionDenied                     bool `json:",omitempty"`
}

type skillTerminalError struct {
	Code       string
	HTTPStatus int
	WillRetry  bool
}

type skillLiveReceipt struct {
	Model, ThreadID, TurnID                                             string
	SkillID, NativeSkillName, ContentVersion, NativePackageVersion      string
	InstalledEntrypoint, TestedResource, ReleaseSHA256, InstalledSHA256 string
	UserPrompt                                                          string
	StructuredSkillInputs                                               int
	Visibility                                                          []visibilitySample
	CatalogueMatched, ExplicitBodyInjected                              bool
	Reads                                                               []skillToolRead
	ThreadStatus, TurnStatus                                            string
	Errors                                                              []skillTerminalError
	FinalAnswer                                                         string
	FinalAnswerSource                                                   string
}

type skillTurnSignals struct {
	mu     sync.Mutex
	byTurn map[string][]skillTerminalError
}

func (s *skillTurnSignals) observe(method string, raw json.RawMessage) {
	if method != "error" && method != "turn/completed" {
		return
	}
	type wireError struct {
		Info json.RawMessage `json:"codexErrorInfo"`
	}
	var e struct {
		ThreadID, TurnID string
		WillRetry        bool
		Error            *wireError
		Turn             struct {
			ID    string
			Error *wireError
		}
	}
	if json.Unmarshal(raw, &e) != nil {
		return
	}
	if method == "turn/completed" {
		e.TurnID = e.Turn.ID
		e.Error = e.Turn.Error
	}
	if e.Error == nil || e.ThreadID == "" || e.TurnID == "" {
		return
	}
	fact := skillTerminalError{WillRetry: e.WillRetry}
	var variants map[string]struct{ HTTPStatusCode int }
	if json.Unmarshal(e.Error.Info, &fact.Code) != nil && json.Unmarshal(e.Error.Info, &variants) == nil {
		for name, details := range variants {
			fact.Code = name
			fact.HTTPStatus = details.HTTPStatusCode
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byTurn == nil {
		s.byTurn = make(map[string][]skillTerminalError)
	}
	key := e.ThreadID + "/" + e.TurnID
	for _, old := range s.byTurn[key] {
		if old == fact {
			return
		}
	}
	s.byTurn[key] = append(s.byTurn[key], fact)
}

func (s *skillTurnSignals) errors(thread, turn string) []skillTerminalError {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]skillTerminalError(nil), s.byTurn[thread+"/"+turn]...)
}

// A thread can be in systemError and still have a failed turn with a precise
// native error. Read the turn before the isolated installation is cleaned up.
func (e *skillLiveReceipt) wait(ctx context.Context, runtime *codex.Manager) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		status, err := runtime.ReadThreadStatus(ctx, e.ThreadID)
		if err != nil {
			return err
		}
		e.ThreadStatus = status
		if status != "idle" && status != "systemError" {
			continue
		}
		raw, err := runtime.ReadThread(ctx, e.ThreadID)
		if err != nil {
			if strings.Contains(err.Error(), "not materialized yet") {
				continue
			}
			return err
		}
		var history struct {
			Turns []struct {
				ID, Status string
				Items      []struct{ Type, Phase, Text string }
			}
		}
		if err = json.Unmarshal(raw, &history); err != nil {
			return err
		}
		for _, turn := range history.Turns {
			if turn.ID != e.TurnID {
				continue
			}
			e.TurnStatus = turn.Status
			switch turn.Status {
			case "completed":
				for _, item := range turn.Items {
					if item.Type == "agentMessage" && (item.Phase == "final_answer" || item.Phase == "finalAnswer") && item.Text != "" {
						e.FinalAnswer = item.Text
						e.FinalAnswerSource = "thread/read final agentMessage"
					}
				}
				return nil
			case "failed", "interrupted":
				return nil
			}
		}
	}
}

func toolResultText(raw json.RawMessage) string {
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return plain
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		if block.Type == "input_text" || block.Type == "text" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Only retain public outputs for commands addressed to this exact installed
// package. A tool result from a different call cannot satisfy a resource read.
func (e *skillLiveReceipt) readRollout(input io.Reader, entry string, headings []string) error {
	d := json.NewDecoder(input)
	pending := map[string]skillToolRead{}
	root := filepath.Dir(entry)
	for line := 1; ; line++ {
		var row struct {
			Type    string
			Payload json.RawMessage
		}
		if err := d.Decode(&row); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if row.Type == "event_msg" {
			var event struct {
				Type       string
				TurnID     string `json:"turn_id"`
				LastAnswer string `json:"last_agent_message"`
			}
			if err := json.Unmarshal(row.Payload, &event); err != nil {
				return err
			}
			if e.TurnStatus == "completed" && (event.Type == "task_complete" || event.Type == "turn_complete") && event.TurnID == e.TurnID && event.LastAnswer != "" {
				e.FinalAnswer = event.LastAnswer
				e.FinalAnswerSource = "native turn completion"
			}
			continue
		}
		if row.Type != "response_item" {
			continue
		}
		var item struct {
			Type, Name, Role, Arguments string
			CallID                      string `json:"call_id"`
			Output                      json.RawMessage
			Content                     []struct{ Type, Text string }
		}
		if err := json.Unmarshal(row.Payload, &item); err != nil {
			return err
		}
		switch item.Type {
		case "message":
			for _, c := range item.Content {
				if item.Role == "developer" && strings.Contains(c.Text, "(file: "+entry+")") {
					e.CatalogueMatched = true
				}
				if item.Role == "user" && strings.HasPrefix(c.Text, "<skill>") && strings.Contains(c.Text, "<path>"+entry+"</path>") {
					e.ExplicitBodyInjected = true
				}
			}
		case "function_call":
			if item.CallID == "" {
				continue
			}
			resource := ""
			switch {
			case strings.Contains(item.Arguments, filepath.Base(e.TestedResource)):
				resource = e.TestedResource
			case strings.Contains(item.Arguments, "SKILL.md"):
				resource = "SKILL.md"
			}
			if resource != "" {
				read := skillToolRead{CallID: item.CallID, Tool: item.Name, Resource: resource,
					CallLine: line, CommandSHA256: digest([]byte(item.Arguments)), InstallDirInCall: strings.Contains(item.Arguments, root)}
				var args struct{ Cmd string }
				if json.Unmarshal([]byte(item.Arguments), &args) == nil && read.InstallDirInCall && len(args.Cmd) < 1024 && !strings.ContainsAny(args.Cmd, "\n\r") {
					fields := strings.Fields(args.Cmd)
					if len(fields) > 0 {
						switch filepath.Base(fields[0]) {
						case "cat", "head", "sed", "rg", "nl", "awk", "grep":
							read.Command = strings.ReplaceAll(args.Cmd, root, "<installed-skill>")
						}
					}
				}
				pending[item.CallID] = read
			}
		case "function_call_output":
			read, ok := pending[item.CallID]
			if !ok {
				continue
			}
			delete(pending, item.CallID)
			out := toolResultText(item.Output)
			read.OutputLine = line
			read.InstallDirInOutput = strings.Contains(out, root)
			read.PermissionDenied = strings.Contains(out, "Operation not permitted") || strings.Contains(out, "Permission denied")
			read.OutputSHA256 = digest([]byte(out))
			for _, heading := range headings {
				if strings.Contains(out, heading) {
					read.ObservedHeadings = append(read.ObservedHeadings, heading)
				}
			}
			e.Reads = append(e.Reads, read)
		}
	}
}

func (e *skillLiveReceipt) capture(account, entry string, headings []string) error {
	matches, err := filepath.Glob(filepath.Join(account, "runtime/sessions/*/*/*", "rollout-*-"+e.ThreadID+".jsonl"))
	if err != nil {
		return err
	}
	if len(matches) != 1 {
		return fmt.Errorf("expected one native rollout, got %d", len(matches))
	}
	f, err := os.Open(matches[0])
	if err != nil {
		return err
	}
	defer f.Close()
	return e.readRollout(f, entry, headings)
}

func (e *skillLiveReceipt) matched(c skillAuditCase) bool {
	if e.TurnStatus != "completed" || !e.CatalogueMatched || e.ExplicitBodyInjected != c.Explicit || (e.StructuredSkillInputs != 0) != c.Explicit || e.ReleaseSHA256 == "" || e.InstalledSHA256 != e.ReleaseSHA256 {
		return false
	}
	seen := map[string]bool{}
	for _, read := range e.Reads {
		if read.Resource == c.Resource && (read.InstallDirInCall || read.InstallDirInOutput) && !read.PermissionDenied {
			for _, h := range read.ObservedHeadings {
				seen[h] = true
			}
		}
	}
	for _, h := range c.RequiredHeadings {
		if !seen[h] || !strings.Contains(e.FinalAnswer, h) {
			return false
		}
	}
	return true
}

func (e *skillLiveReceipt) save(directory string) (string, error) {
	if !filepath.IsAbs(directory) {
		return "", fmt.Errorf("absolute evidence directory required")
	}
	path := filepath.Join(directory, e.SkillID+"-"+e.TurnID+".json")
	raw, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	if _, err = f.Write(append(raw, '\n')); err != nil {
		f.Close()
		return "", err
	}
	return path, f.Close()
}

func TestSkillEvidenceAttributesHeadingsToTheirRead(t *testing.T) {
	const root = "/test-account/runtime/skills/sample"
	const resource = "templates/checklist.md"
	headings := []string{"Sample checklist", "First step"}
	scenario := skillAuditCase{Resource: resource, RequiredHeadings: headings}
	for _, test := range []struct {
		name, templateOutput string
		passed               bool
	}{
		{"other document contains the headings", "General template notice", false},
		{"template contains both headings", "# Sample checklist\n## First step", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var rows strings.Builder
			enc := json.NewEncoder(&rows)
			item := func(v map[string]any) {
				t.Helper()
				if err := enc.Encode(map[string]any{"type": "response_item", "payload": v}); err != nil {
					t.Fatal(err)
				}
			}
			item(map[string]any{"type": "message", "role": "developer", "content": []map[string]string{{"text": "- sample: checklist (file: " + root + "/SKILL.md)"}}})
			for _, r := range []struct{ id, file, output string }{
				{"template", resource, test.templateOutput},
				{"guide", "SKILL.md", "# Sample checklist\n## First step"},
			} {
				args, _ := json.Marshal(map[string]string{"cmd": "cat " + root + "/" + r.file})
				item(map[string]any{"type": "function_call", "name": "exec_command", "call_id": r.id, "arguments": string(args)})
				item(map[string]any{"type": "function_call_output", "call_id": r.id, "output": r.output})
			}
			record := skillLiveReceipt{TurnStatus: "completed", TestedResource: resource, ReleaseSHA256: "sample-digest", InstalledSHA256: "sample-digest", FinalAnswer: "Sample checklist and First step"}
			if err := record.readRollout(strings.NewReader(rows.String()), root+"/SKILL.md", headings); err != nil {
				t.Fatal(err)
			}
			if got := record.matched(scenario); got != test.passed {
				t.Fatalf("correlated result %t, expected %t", got, test.passed)
			}
			record.TurnStatus = "failed"
			if record.matched(scenario) {
				t.Fatal("a failed turn was counted as a completed answer")
			}
		})
	}
}
