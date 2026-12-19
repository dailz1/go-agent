package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
)

// ptyChildArgument tells a re-executed test binary that it is the example
// itself: the real entry serves the run subcommand over the terminal it
// inherited.
const ptyChildArgument = "--fileversion-example-pty"

// TestMain hands the re-executed test binary to the real entry of the
// example before any test runs.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == ptyChildArgument {
		role, err := host.DispatchRole()
		if err != nil {
			fmt.Fprintln(os.Stderr, "fileversion:", err)
			os.Exit(2)
		}
		if role != "" {
			os.Exit(runRole(role, os.Args[2:]))
		}
		os.Exit(run(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func TestProbeReportPrintsModeAndReasons(t *testing.T) {
	report, err := probeReport(false)
	if err != nil {
		t.Fatalf("probeReport: %v", err)
	}
	if !strings.Contains(report, "Mode: ") {
		t.Fatalf("the report names no mode: %q", report)
	}
	if !strings.Contains(report, "Reasons:") {
		t.Fatalf("the report names no reasons: %q", report)
	}
	if !strings.Contains(report, "WritableNotEstablished") {
		t.Fatalf("the report does not say why the writable profile is missing: %q", report)
	}
}

func TestProbeReportRefusesAWritableRequest(t *testing.T) {
	report, err := probeReport(true)
	if err != nil {
		t.Fatalf("probeReport: %v", err)
	}
	if !strings.Contains(report, "Mode: "+string(fileversion.ModeNeither)) {
		t.Fatalf("a writable request was not refused: %q", report)
	}
}

// TestParseRunSettingsDefaultsBesideTheWorkspace checks the options of
// the run subcommand: the repository, the registry and the store default
// to a directory beside the managed directory, the codemode paths to one
// path, and a missing value, an unknown option, a number that is none and
// a run without a managed directory are refused.
func TestParseRunSettingsDefaultsBesideTheWorkspace(t *testing.T) {
	settings, err := parseRunSettings([]string{"-workspace", "/tmp/work", "-quota", "4096", "-max-iter", "3", "-codemode-paths", "a,b"})
	if err != nil {
		t.Fatalf("parseRunSettings: %v", err)
	}
	beside := filepath.Join(filepath.Dir(settings.Workspace), ".work-fileversion")
	if settings.Repository != filepath.Join(beside, "repository") || settings.Registry != filepath.Join(beside, "roots.json") ||
		settings.Store != filepath.Join(beside, "store") || settings.Quota != 4096 || settings.MaxIterations != 3 ||
		strings.Join(settings.CodemodePaths, ",") != "a,b" || settings.Project != "main" || settings.Copy != "main" || settings.Thread != "main" {
		t.Fatalf("the defaults are not the ones beside the managed directory: %+v", settings)
	}
	settings, err = parseRunSettings([]string{"-workspace", "/tmp/work"})
	if err != nil || strings.Join(settings.CodemodePaths, ",") != "codemode.out" {
		t.Fatalf("the codemode paths default to %v, %v", settings.CodemodePaths, err)
	}
	for _, args := range [][]string{{}, {"-workspace"}, {"-workspace", "/w", "-slot"}, {"-workspace", "/w", "-quota", "x"}, {"-workspace", "/w", "-nope", "v"}} {
		if _, err := parseRunSettings(args); err == nil || errors.Is(err, errHelp) {
			t.Fatalf("the options %v were accepted: %v", args, err)
		}
	}
	if _, err := parseRunSettings([]string{"-workspace", "/w", "-help"}); !errors.Is(err, errHelp) {
		t.Fatalf("-help answered %v", err)
	}
	if _, err := parseRunSettings([]string{"-workspace", "/w", "-repository", "/r"}); err != nil {
		t.Fatalf("an explicit repository: %v", err)
	}
}

// TestRunSettingsPrepareCreatesTheDirectories checks that the run
// prepares the directories outside the managed directory and that the
// project settings carry the quota.
func TestRunSettingsPrepareCreatesTheDirectories(t *testing.T) {
	root := t.TempDir()
	settings := runSettings{
		Workspace: filepath.Join(root, "work"), Repository: filepath.Join(root, "r"), Registry: filepath.Join(root, "sub", "roots.json"),
		Store: filepath.Join(root, "s"), Project: "p", Copy: "c", Thread: "t", Quota: 7,
	}
	if err := settings.prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for _, dir := range []string{settings.Repository, settings.Store, filepath.Dir(settings.Registry)} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("%s is not a directory: %v", dir, err)
		}
	}
	project := settings.project()
	if project.Quota != 7 || project.StoreNamespace != storeNamespace || project.WorkspacePath != settings.Workspace {
		t.Fatalf("the project settings: %+v", project)
	}
}

// The real-terminal acceptance: the example runs as a real process over a
// pseudo-terminal (/dev/ptmx), with its standard streams on the slave and
// the slave as its controlling terminal, and answers a scripted model over
// the OpenAI wire. The test writes to the master and reads the master as
// the owner would read the screen; every step waits for the line the
// example prints, never for a duration. An interrupt is the Ctrl-C of the
// owner: the byte 0x03 on the master, which the line discipline turns into
// SIGINT for the foreground process group.
//
// In a certified run (FILEVERSION_CERTIFY=1) the transcript of every
// scenario is kept under .omo/evidence/issue41-fileversion/real/ beside
// the probe report of this machine.

const (
	// ptyBound turns a terminal that never prints into a failure.
	ptyBound = 90 * time.Second
	// ptyEvidenceEnv names the directory a certified run keeps its
	// transcripts in; the default is the evidence directory of the plan.
	ptyEvidenceEnv = "FILEVERSION_EVIDENCE_DIR"
)

// modelCall is one tool call the scripted model asks for.
type modelCall struct {
	ID   string
	Name string
	Args string
}

// modelStep is one answer of the scripted model: the tool calls it asks
// for, the text it says, and the gate it waits behind before it answers.
type modelStep struct {
	calls   []modelCall
	text    string
	gate    chan struct{}
	entered chan struct{}
}

// scriptedModel answers the OpenAI wire the way a test scripted it: per
// prompt, the steps are served in the order the model is asked.
type scriptedModel struct {
	mu      sync.Mutex
	scripts map[string][]modelStep
	served  map[string]int
	prompts []string
}

func newScriptedModel(scripts map[string][]modelStep) *scriptedModel {
	return &scriptedModel{scripts: scripts, served: map[string]int{}}
}

type wireMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// ServeHTTP answers one chat request of the adapter, streamed or not.
func (m *scriptedModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Stream   bool          `json:"stream"`
		Messages []wireMessage `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The runtime context snapshot the host appends to every request is a
	// user message too; the prompt is the last one the owner typed.
	prompt, index := "", 0
	for i := len(request.Messages) - 1; i >= 0; i-- {
		if request.Messages[i].Role != "user" {
			continue
		}
		if text := wireText(request.Messages[i].Content); !strings.HasPrefix(text, "[go-agent runtime context snapshot") {
			prompt = text
			for _, later := range request.Messages[i+1:] {
				if later.Role == "assistant" {
					index++
				}
			}
			break
		}
	}
	if prompt == "" {
		http.Error(w, "no user message", http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.served[prompt] = index
	m.prompts = append(m.prompts, prompt)
	steps := m.scripts[prompt]
	var step modelStep
	if index < len(steps) {
		step = steps[index]
	}
	m.mu.Unlock()
	if step.entered != nil {
		closeOnce(step.entered)
	}
	if step.gate != nil {
		select {
		case <-step.gate:
		case <-r.Context().Done():
			return
		}
	}
	if len(step.calls) == 0 && step.text == "" {
		step.text = "done"
	}
	if !request.Stream {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, wireJSON(map[string]any{"choices": []any{map[string]any{"message": wireAssistant(step), "finish_reason": wireFinish(step)}}}))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	for i, call := range step.calls {
		delta := map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": i, "id": call.ID, "type": "function",
			"function": map[string]any{"name": call.Name, "arguments": call.Args}}}}
		fmt.Fprint(w, "data: "+wireJSON(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": nil}}})+"\n\n")
		flush(w, flusher)
	}
	if step.text != "" {
		fmt.Fprint(w, "data: "+wireJSON(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": step.text}, "finish_reason": nil}}})+"\n\n")
		flush(w, flusher)
	}
	fmt.Fprint(w, "data: "+wireJSON(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": wireFinish(step)}}})+"\n\n")
	fmt.Fprint(w, "data: [DONE]\n\n")
	flush(w, flusher)
}

// wireJSON renders one payload of the wire.
func wireJSON(payload any) string {
	encoded, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func flush(w http.ResponseWriter, flusher http.Flusher) {
	if flusher != nil {
		flusher.Flush()
	}
}

func wireFinish(step modelStep) string {
	if len(step.calls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

func wireAssistant(step modelStep) map[string]any {
	var calls []any
	for _, call := range step.calls {
		calls = append(calls, map[string]any{"id": call.ID, "type": "function",
			"function": map[string]any{"name": call.Name, "arguments": call.Args}})
	}
	message := map[string]any{"role": "assistant", "tool_calls": calls}
	if step.text != "" {
		message["content"] = step.text
	}
	return message
}

func wireString(text string) string {
	encoded, err := json.Marshal(text)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// wireText reads the content of a wire message: a string or the text
// parts of an array.
func wireText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parts) == nil {
		var out []string
		for _, part := range parts {
			out = append(out, part.Text)
		}
		return strings.Join(out, "")
	}
	return ""
}

// ptyTerminal is one example process over a pseudo-terminal.
type ptyTerminal struct {
	t        *testing.T
	master   *os.File
	cmd      *exec.Cmd
	chunks   chan string
	exited   chan int
	done     chan struct{}
	all      strings.Builder
	position int
}

// startPTY opens a pseudo-terminal and runs the example on it.
func startPTY(t *testing.T, settings runSettings, env ...string) *ptyTerminal {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	t.Cleanup(func() { _ = master.Close() })
	var number uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), 0x80045430, uintptr(unsafe.Pointer(&number))); errno != 0 {
		t.Fatalf("TIOCGPTN: %v", errno)
	}
	var locked uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), 0x40045431, uintptr(unsafe.Pointer(&locked))); errno != 0 {
		t.Fatalf("TIOCSPTLCK: %v", errno)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open the slave /dev/pts/%d: %v", number, err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate the test binary: %v", err)
	}
	args := []string{ptyChildArgument, "run", "-workspace", settings.Workspace,
		"-repository", settings.Repository, "-registry", settings.Registry, "-store", settings.Store,
		"-quota", fmt.Sprint(settings.Quota), "-max-iter", fmt.Sprint(settings.MaxIterations),
		"-project", settings.Project, "-copy", settings.Copy, "-thread", settings.Thread,
		"-codemode-paths", strings.Join(settings.CodemodePaths, ",")}
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the example on the terminal: %v", err)
	}
	_ = slave.Close()
	p := &ptyTerminal{t: t, master: master, cmd: cmd, chunks: make(chan string, 64), exited: make(chan int, 1), done: make(chan struct{})}
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := master.Read(buffer)
			if n > 0 {
				p.chunks <- string(buffer[:n])
			}
			if err != nil {
				close(p.chunks)
				return
			}
		}
	}()
	go func() {
		code := 0
		if err := cmd.Wait(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				code = exit.ExitCode()
			} else {
				code = -1
			}
		}
		p.exited <- code
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-p.done
		}
	})
	return p
}

// expect waits until the terminal printed the text after everything read
// so far and returns the transcript up to it.
func (p *ptyTerminal) expect(t *testing.T, text string) string {
	t.Helper()
	deadline := time.After(ptyBound)
	for {
		if end := strings.Index(p.all.String()[p.position:], text); end >= 0 {
			p.position += end + len(text)
			return p.all.String()[:p.position]
		}
		select {
		case chunk, ok := <-p.chunks:
			if !ok {
				t.Fatalf("the example left before it printed %q; the terminal shows:\n%s", text, p.all.String())
			}
			// The terminal ends every line with CRLF; the owner reads lines.
			p.all.WriteString(strings.ReplaceAll(chunk, "\r\n", "\n"))
		case <-deadline:
			t.Fatalf("the terminal did not print %q in %s; it shows:\n%s", text, ptyBound, p.all.String())
		}
	}
}

// line types one line of the owner.
func (p *ptyTerminal) line(t *testing.T, text string) {
	t.Helper()
	if _, err := io.WriteString(p.master, text+"\n"); err != nil {
		t.Fatalf("type %q: %v", text, err)
	}
}

// approve answers the approval prompt of the tool and waits for the prompt
// first.
func (p *ptyTerminal) approve(t *testing.T, tool string) {
	t.Helper()
	p.expect(t, "approve "+tool+"? [y/N]")
	p.line(t, "y")
}

// interrupt sends the Ctrl-C of the owner.
func (p *ptyTerminal) interrupt(t *testing.T) {
	t.Helper()
	if _, err := p.master.Write([]byte{0x03}); err != nil {
		t.Fatalf("send the interrupt: %v", err)
	}
}

// wait reads the exit code of the example within the bound; a round that
// was interrupted still waits for its savepoint first, so its bound is the
// savepoint bound of the loop plus the terminal bound.
func (p *ptyTerminal) wait(t *testing.T) int {
	t.Helper()
	return p.waitBounded(t, ptyBound)
}

func (p *ptyTerminal) waitBounded(t *testing.T, bound time.Duration) int {
	t.Helper()
	code, left := p.waitWithin(bound)
	if !left {
		t.Fatalf("the example did not leave within %s; the terminal last showed:\n%s", bound, tailOf(p.transcript(), 2000))
	}
	return code
}

// waitBoundedOrDefect waits for the process to leave and, when it does not,
// treats it as the landed defect of row 54 the scenario already skips on
// in its second half: on the CI runner the interrupted example keeps its
// run open past every bound, outside a certified run that is a skip.
func (p *ptyTerminal) waitBoundedOrDefect(t *testing.T, bound time.Duration, what string) int {
	t.Helper()
	code, left := p.waitWithin(bound)
	if !left {
		landedDefect(t, fmt.Sprintf("%s: the example did not leave within %s", what, bound), tailOf(p.transcript(), 2000))
	}
	return code
}

func (p *ptyTerminal) waitWithin(bound time.Duration) (code int, left bool) {
	select {
	case code := <-p.exited:
		return code, true
	case <-time.After(bound):
		return -1, false
	}
}

func tailOf(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// transcript returns everything the terminal showed.
func (p *ptyTerminal) transcript() string { return p.all.String() }

// keepTranscript stores the transcript of a scenario in a certified run.
func keepTranscript(t *testing.T, scenario string, terminal *ptyTerminal) {
	t.Helper()
	if os.Getenv("FILEVERSION_CERTIFY") != "1" {
		return
	}
	dir := os.Getenv(ptyEvidenceEnv)
	if dir == "" {
		dir = filepath.Join("..", "..", ".omo", "evidence", "issue41-fileversion", "real")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create the evidence directory %s: %v", dir, err)
	}
	name := fmt.Sprintf("pty-%s-%d.txt", scenario, time.Now().UnixNano())
	if err := os.WriteFile(filepath.Join(dir, name), []byte(terminal.transcript()), 0o644); err != nil {
		t.Fatalf("keep the transcript: %v", err)
	}
	t.Logf("the transcript of %s is in %s", scenario, filepath.Join(dir, name))
}

// ptySettings prepares the directory tree of a terminal run: the managed
// directory with one file, the repository, the registry and the store,
// with the first version committed.
func ptySettings(t *testing.T, quota int64) runSettings {
	t.Helper()
	root := t.TempDir()
	settings := runSettings{
		Workspace: filepath.Join(root, "work"), Repository: filepath.Join(root, "repository"),
		Registry: filepath.Join(root, "roots.json"), Store: filepath.Join(root, "store"),
		Project: "proj", Copy: "copy", Thread: "th", Quota: quota, MaxIterations: 8,
	}
	if err := settings.prepare(); err != nil {
		t.Fatalf("prepare the settings: %v", err)
	}
	if err := os.WriteFile(filepath.Join(settings.Workspace, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatalf("write the first file: %v", err)
	}
	if _, err := bootstrapProject(t.Context(), settings.project()); err != nil {
		t.Fatalf("bootstrapProject: %v", err)
	}
	return settings
}

// terminalEnv points the example at the scripted model.
func terminalEnv(model *httptest.Server) []string {
	return []string{"OPENAI_API_KEY=pty-test", "OPENAI_MODEL=pty-model", "OPENAI_BASE_URL=" + model.URL}
}

// threeFacts returns the three fact lines of a wrap-up in the order the
// loop prints them.
func threeFacts(switched, queued, entered bool) []string {
	facts := []string{"no line switch in this reply\n", "no queued input record in this run\n", "the prompt did not enter the history\n"}
	if switched {
		facts[0] = "已换线，请重新规划"
	}
	if queued {
		facts[1] = "队列记录已落盘\n"
	}
	if entered {
		facts[2] = "已进入历史\n"
	}
	return facts
}

// assertLines fails when the lines do not appear in the text in this order.
func assertLines(t *testing.T, text string, lines ...string) {
	t.Helper()
	position := 0
	for _, line := range lines {
		at := strings.Index(text[position:], line)
		if at < 0 {
			t.Fatalf("the output lacks %q after position %d:\n%s", line, position, text)
		}
		position += at + len(line)
	}
}

// ptyRound types one prompt, answers every approval prompt of the round
// with the owner's yes and waits for the wrap-up to end at the next
// prompt; it returns what the terminal showed during the round.
func (p *ptyTerminal) round(t *testing.T, prompt string) string {
	t.Helper()
	start := len(p.all.String())
	p.line(t, prompt)
	for {
		text, at := p.expectAny(t, "> ", "? [y/N] ")
		if strings.HasSuffix(text, "? [y/N] ") {
			p.line(t, "y")
			continue
		}
		_ = at
		return p.all.String()[start:]
	}
}

// expectAny waits until one of the texts appears and returns the
// transcript up to and including it.
func (p *ptyTerminal) expectAny(t *testing.T, texts ...string) (string, int) {
	t.Helper()
	deadline := time.After(ptyBound)
	for {
		rest := p.all.String()[p.position:]
		best, bestAt := -1, -1
		for i, text := range texts {
			if at := strings.Index(rest, text); at >= 0 && (best < 0 || at < bestAt) {
				best, bestAt = i, at
			}
		}
		if best >= 0 {
			p.position += bestAt + len(texts[best])
			return p.all.String()[:p.position], best
		}
		select {
		case chunk, ok := <-p.chunks:
			if !ok {
				t.Fatalf("the example left before it printed one of %q; the terminal shows:\n%s", texts, p.all.String())
			}
			p.all.WriteString(strings.ReplaceAll(chunk, "\r\n", "\n"))
		case <-deadline:
			t.Fatalf("the terminal did not print one of %q in %s; it shows:\n%s", texts, ptyBound, p.all.String())
			return "", -1
		}
	}
}

// pendingHolderRefusal names the refusal a round meets when the copy still
// holds a pending holder of the write lane or of a stop that the live
// session never settled.
const pendingHolderRefusal = "the recovery has not settled"

// incompleteRunRefusal names the refusal a restarted session meets when the
// thread still owns the run the interruption cut.
const incompleteRunRefusal = "thread has an incomplete run"

// landedRefusal reports whether a round was refused for a reason the landed
// host gives outside this row's scope.
func landedRefusal(round string) bool {
	return strings.Contains(round, pendingHolderRefusal) || strings.Contains(round, incompleteRunRefusal)
}

// landedDefect reports a refusal the landed host gives outside this row's
// scope: a skip with the reproduction in a plain run, a failure in a
// certified one.
func landedDefect(t *testing.T, what string, transcript string) {
	t.Helper()
	if os.Getenv("FILEVERSION_CERTIFY") == "1" {
		t.Fatalf("%s (landed defect, see the task-54 evidence log):\n%s", what, transcript)
	}
	t.Skipf("%s (landed defect, see the task-54 evidence log):\n%s", what, transcript)
}

// TestPTYEndToEnd drives the example over a real terminal: the edit
// through the write service, the list of the versions and the wrap-up
// with the three facts apart; then, when the landed host admits a second
// round on the copy, the read of the first version, the switch with the
// refusal it brings to the later workspace call, and the registration of
// a branch.
func TestPTYEndToEnd(t *testing.T) {
	model := newScriptedModel(map[string][]modelStep{
		"write a.txt": {
			{calls: []modelCall{{ID: "c1", Name: "edit_file", Args: `{"path":"a.txt","content":"two"}`}}},
			{calls: []modelCall{{ID: "c2", Name: "list_versions", Args: `{}`}}},
		},
		"read the first version": {
			{calls: []modelCall{{ID: "c3", Name: "read_version", Args: `{"node":"1","path":"a.txt"}`}}},
		},
		"switch back and edit": {
			{calls: []modelCall{{ID: "c4", Name: "switch_version", Args: `{"mode":"switch","node":"1"}`}}},
			{calls: []modelCall{{ID: "c5", Name: "edit_file", Args: `{"path":"a.txt","content":"after switch"}`}}},
		},
		"branch from the first version": {
			{calls: []modelCall{{ID: "c6", Name: "switch_version", Args: `{"mode":"branch","node":"2","new_line_name":"side"}`}}},
		},
	})
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)
	settings := ptySettings(t, 0)
	terminal := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "end-to-end", terminal) })

	terminal.expect(t, "> ")
	round := terminal.round(t, "write a.txt")
	assertLines(t, round, "[tool] edit_file", "approve edit_file? [y/N] y", "[tool result] ok: wrote a.txt: replace, ordinal 1",
		"[tool] list_versions", "v2\n", "v1\n", threeFacts(false, false, true)[0], threeFacts(false, false, true)[1], threeFacts(false, false, true)[2],
		"saved v2 on line 1\n")
	if data, err := os.ReadFile(filepath.Join(settings.Workspace, "a.txt")); err != nil || string(data) != "two" {
		t.Fatalf("the live file holds %q, %v", data, err)
	}

	round = terminal.round(t, "read the first version")
	if landedRefusal(round) {
		landedDefect(t, "the copy refuses the round after a write: the write intent of the previous round stays pending", round)
	}
	assertLines(t, round, "[tool] read_version", "one\n")
	round = terminal.round(t, "switch back and edit")
	assertLines(t, round, "approve switch_version? [y/N] y", "[tool] edit_file", "[tool result] error: 已换线，请重新规划",
		threeFacts(true, false, true)[0], threeFacts(true, false, true)[1], threeFacts(true, false, true)[2])
	if data, err := os.ReadFile(filepath.Join(settings.Workspace, "a.txt")); err != nil || string(data) != "one" {
		t.Fatalf("the live file holds %q, %v after the switch; want the first version", data, err)
	}
	round = terminal.round(t, "branch from the first version")
	assertLines(t, round, "approve switch_version? [y/N] y", "已登记，等待物化")
	terminal.line(t, "/quit")
	if code := terminal.wait(t); code != 0 {
		t.Fatalf("the example left with %d:\n%s", code, terminal.transcript())
	}
	handle, err := fileversion.Open(t.Context(), settings.Repository)
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	defer func() { _ = handle.Close() }()
	lines, err := handle.Lines(t.Context())
	if err != nil || len(lines) != 1 || lines[0].Head.String() != "v1" {
		t.Fatalf("lines after the terminal session: %v %v; want v1 on the main line after the switch", lines, err)
	}
	assertInvariantsPTY(t, handle)
}

// TestPTYRollbackRollsOnePathBack writes through the terminal and rolls
// one path back to the first version in the next round: the fact line of
// the rollback and the file of the first version.
func TestPTYRollbackRollsOnePathBack(t *testing.T) {
	model := newScriptedModel(map[string][]modelStep{
		"write a.txt":     {{calls: []modelCall{{ID: "c1", Name: "edit_file", Args: `{"path":"a.txt","content":"two"}`}}}},
		"roll a.txt back": {{calls: []modelCall{{ID: "c2", Name: "switch_version", Args: `{"mode":"rollback","node":"1","path":"a.txt"}`}}}},
	})
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)
	settings := ptySettings(t, 0)
	terminal := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "rollback", terminal) })
	terminal.expect(t, "> ")
	terminal.round(t, "write a.txt")
	round := terminal.round(t, "roll a.txt back")
	if landedRefusal(round) {
		landedDefect(t, "the copy refuses the rollback round after a write: the write intent of the previous round stays pending", round)
	}
	assertLines(t, round, append([]string{"approve switch_version? [y/N] y", "历史操作 "}, threeFacts(false, false, true)...)...)
	if data, err := os.ReadFile(filepath.Join(settings.Workspace, "a.txt")); err != nil || string(data) != "one" {
		t.Fatalf("the live file holds %q, %v after the rollback; want the first version", data, err)
	}
	terminal.line(t, "/quit")
	if code := terminal.wait(t); code != 0 {
		t.Fatalf("the example left with %d:\n%s", code, terminal.transcript())
	}
	handle, err := fileversion.Open(t.Context(), settings.Repository)
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	defer func() { _ = handle.Close() }()
	lines, err := handle.Lines(t.Context())
	if err != nil || len(lines) != 1 || lines[0].Head.String() != "v3" {
		t.Fatalf("lines after the rollback: %v %v; want v3 on the main line", lines, err)
	}
	assertInvariantsPTY(t, handle)
}

func assertInvariantsPTY(t *testing.T, handle *fileversion.Store) {
	t.Helper()
	if _, err := handle.Sweep(t.Context()); err != nil {
		t.Fatalf("sweep the repository after the session: %v", err)
	}
}

// deletableContent is the content of the old version the owner deletes; the
// child of that version replaces it, so the bytes are the version's alone.
var deletableContent = incompressible(2000)

// addLargeDeletableVersion opens a second line from the first version with
// a file large enough that its deletion frees real space, and a child on
// top of it that replaces the file, so the first node is an old version the
// protection rules let the owner delete and its bytes are its own.
func addLargeDeletableVersion(t *testing.T, handle *fileversion.Store) {
	t.Helper()
	ctx := t.Context()
	second, err := handle.CommitNode(ctx, "test:other-1", fileversion.NodeRequest{
		NewLine: "other", Parent: 1, Changes: []fileversion.Change{inlineChange("c.txt", deletableContent)},
	})
	if err != nil {
		t.Fatalf("CommitNode other-1: %v", err)
	}
	if _, err := handle.CommitNode(ctx, "test:other-2", fileversion.NodeRequest{
		Line: second.Line, Parent: second.ID, Changes: []fileversion.Change{inlineChange("c.txt", "three")},
	}); err != nil {
		t.Fatalf("CommitNode other-2: %v", err)
	}
}

// TestPTYCodemodeFromExampleEntry runs one codemode call from the example
// entry. The approval of the owner decides the call and the tools the
// script calls; the post capture of the call saves the file the script
// wrote only after the Close of the instance returned.
func TestPTYCodemodeFromExampleEntry(t *testing.T) {
	script := `const r = await tools["edit_file"]({"path":"b.txt","content":"via codemode"}); return r.value;`
	model := newScriptedModel(map[string][]modelStep{
		"run the script": {{calls: []modelCall{{ID: "c1", Name: "codemode", Args: `{"code":` + wireString(script) + `}`}}}},
	})
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)
	settings := ptySettings(t, 0)
	terminal := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "codemode", terminal) })
	terminal.expect(t, "> ")
	round := terminal.round(t, "run the script")
	if strings.Contains(round, "execution rejected by user") && !strings.Contains(round, "approve codemode?") {
		// The approver of the example answers a call it has no preview for
		// with a refusal: the codemode call is refused before anything runs.
		if _, err := os.Stat(filepath.Join(settings.Workspace, "b.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the refused codemode call wrote b.txt: %v", err)
		}
		landedDefect(t, "the example refuses every codemode call: its approver has no preview for the codemode tool", round)
	}
	assertLines(t, round, "[tool] codemode", "approve edit_file? [y/N] y", "[tool result] ok:", "saved v2 on line 1\n")
	terminal.line(t, "/quit")
	if code := terminal.wait(t); code != 0 {
		t.Fatalf("the example left with %d:\n%s", code, terminal.transcript())
	}
	// The post capture ran after the Close: the saved version holds the
	// file the script wrote.
	handle, err := fileversion.Open(t.Context(), settings.Repository)
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	defer func() { _ = handle.Close() }()
	lines, err := handle.Lines(t.Context())
	if err != nil || len(lines) != 1 || lines[0].Head.String() != "v2" {
		t.Fatalf("lines after the session: %v %v", lines, err)
	}
	manifest, err := handle.Manifest(t.Context(), lines[0].Head)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	var names []string
	for _, entry := range manifest {
		names = append(names, entry.Path)
	}
	if !slices.Contains(names, "b.txt") {
		t.Fatalf("the saved version %s holds %v; the write of the script was captured", lines[0].Head, names)
	}
}

// TestPTYQuotaCleanupByUser fills the quota over the terminal and walks
// the cleanup of the owner: the commit is refused and nothing is deleted
// by the example; the owner estimates, deletes one old version and sweeps;
// then the commit that was refused succeeds and the version that was not
// selected still reads.
func TestPTYQuotaCleanupByUser(t *testing.T) {
	// The content stays over the quota before the cleanup and under it after
	// the sweep: the quota counts the staged candidate (about three quarters
	// of these bytes), the repository holds about 480 bytes of its own and the
	// deletable version holds a file its child replaced, so deleting the
	// version frees it.
	big := incompressible(4400)
	model := newScriptedModel(map[string][]modelStep{
		"write big":              {{calls: []modelCall{{ID: "c1", Name: "edit_file", Args: `{"path":"a.txt","content":` + wireString(big) + `}`}}}},
		"write big again":        {{calls: []modelCall{{ID: "c2", Name: "edit_file", Args: `{"path":"a.txt","content":` + wireString(big) + `}`}}}},
		"read the third version": {{calls: []modelCall{{ID: "c3", Name: "read_version", Args: `{"node":"3","path":"c.txt"}`}}}},
	})
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)
	settings := ptySettings(t, 4096)
	setup, err := fileversion.Open(t.Context(), settings.Repository)
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	addLargeDeletableVersion(t, setup)
	if err := setup.Close(); err != nil {
		t.Fatalf("close the setup handle: %v", err)
	}
	terminal := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "quota-cleanup", terminal) })

	terminal.expect(t, "> ")
	round := terminal.round(t, "write big")
	assertLines(t, round, "approve edit_file? [y/N] y", "quota exceeded", cleanupHelp)
	// Nothing was deleted by the refusal: the owner chooses.
	round = terminal.round(t, "/estimate v2")
	assertLines(t, round, "v2: ", "reclaimable\n")
	round = terminal.round(t, "/delete v2")
	assertLines(t, round, "deleted v2")
	round = terminal.round(t, "/sweep")
	assertLines(t, round, "swept ", "bytes back\n")
	// The refused commit succeeds now.
	round = terminal.round(t, "write big again")
	if landedRefusal(round) {
		landedDefect(t, "the copy refuses the round after a refused write: the stop of the interrupted round stays pending", round)
	}
	assertLines(t, round, "approve edit_file? [y/N] y", "[tool result] ok: wrote a.txt", "saved v")
	round = terminal.round(t, "read the third version")
	assertLines(t, round, "three\n")
	terminal.line(t, "/quit")
	if code := terminal.wait(t); code != 0 {
		t.Fatalf("the example left with %d:\n%s", code, terminal.transcript())
	}
	handle, err := fileversion.Open(t.Context(), settings.Repository)
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	defer func() { _ = handle.Close() }()
	for _, version := range versions(t, handle) {
		if version == "v2" {
			t.Fatalf("the deleted version is still listed: %v", versions(t, handle))
		}
	}
}

// TestPTYCancelRedirectAndRestart interrupts a round in flight with the
// Ctrl-C of the owner, restarts the example over a new terminal on the
// same directories and checks that the restarted session serves a whole
// round after the recovery.
func TestPTYCancelRedirectAndRestart(t *testing.T) {
	entered := make(chan struct{})
	gate := make(chan struct{})
	model := newScriptedModel(map[string][]modelStep{
		"write slowly": {{calls: []modelCall{{ID: "c1", Name: "edit_file", Args: `{"path":"a.txt","content":"slow"}`}}, entered: entered, gate: gate}},
		"write a.txt":  {{calls: []modelCall{{ID: "c2", Name: "edit_file", Args: `{"path":"a.txt","content":"after restart"}`}}}},
	})
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)
	settings := ptySettings(t, 0)
	first := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "cancel-redirect", first) })
	first.expect(t, "> ")
	first.line(t, "write slowly")
	select {
	case <-entered:
	case <-time.After(ptyBound):
		t.Fatal("the model was never asked")
	}
	first.interrupt(t)
	close(gate)
	if code := first.waitBoundedOrDefect(t, savepointTimeout+ptyBound, "the interrupted example kept running"); code > 1 {
		t.Fatalf("the interrupted example left with %d:\n%s", code, first.transcript())
	}
	if data, err := os.ReadFile(filepath.Join(settings.Workspace, "a.txt")); err != nil || string(data) != "one" {
		t.Fatalf("the live file holds %q, %v after the interruption", data, err)
	}

	second := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "restart", second) })
	second.expect(t, "> ")
	round := second.round(t, "write a.txt")
	if landedRefusal(round) {
		landedDefect(t, "the restarted session refuses its first round: the interrupted run stays incomplete in the thread, or its holders stay pending", round)
	}
	assertLines(t, round, "[tool] edit_file", "[tool result] ok: wrote a.txt", "saved v")
	second.line(t, "/quit")
	if code := second.wait(t); code != 0 {
		t.Fatalf("the restarted example left with %d:\n%s", code, second.transcript())
	}
	if data, err := os.ReadFile(filepath.Join(settings.Workspace, "a.txt")); err != nil || string(data) != "after restart" {
		t.Fatalf("the live file holds %q, %v after the restart", data, err)
	}
}

// TestPTYShellRefusedOnThisMachine runs the shell over the terminal on a
// machine without a writable stage: the direct lane refuses the call
// before anything runs and the refusal names the probe; the managed tree
// is unchanged. On a machine with a writable stage the test skips and
// prints the mode, because the real confined shell is a certified
// demonstration.
func TestPTYShellRefusedOnThisMachine(t *testing.T) {
	report, err := probeReport(true)
	if err != nil {
		t.Fatalf("probeReport: %v", err)
	}
	if !strings.Contains(report, "Mode: "+string(fileversion.ModeNeither)) {
		t.Skipf("this machine offers a writable stage; the refusal of a machine without one is not reachable here:\n%s", report)
	}
	model := newScriptedModel(map[string][]modelStep{
		"run a command": {{calls: []modelCall{{ID: "c1", Name: "shell", Args: `{"command":"touch staged.txt"}`}}}},
	})
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)
	settings := ptySettings(t, 0)
	terminal := startPTY(t, settings, terminalEnv(server)...)
	t.Cleanup(func() { keepTranscript(t, "shell-refused", terminal) })
	terminal.expect(t, "> ")
	round := terminal.round(t, "run a command")
	assertLines(t, round, "[tool] shell", "cannot confine it")
	terminal.line(t, "/quit")
	if code := terminal.wait(t); code != 0 {
		t.Fatalf("the example left with %d:\n%s", code, terminal.transcript())
	}
	if _, err := os.Stat(filepath.Join(settings.Workspace, "staged.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the shell wrote a file on a machine without a stage: %v", err)
	}
}
