package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dave92082/goide/internal/lsp"
)

const (
	readyTimeout   = 20 * time.Minute
	requestTimeout = 3 * time.Minute
	// The server needs a moment to notice a file that just changed on disk.
	settleTime = 400 * time.Millisecond
	// The exit code of a server that refuses to run because of licensing.
	licenseExitCode = 7
)

// Session is a connection to the warm server of one project.
type Session struct {
	client *lsp.Client
	cmd    *exec.Cmd
	stdin  io.Closer
	exited chan struct{}
	log    string
	logPos int64 // where the output of this session starts in the log

	ready     chan struct{}
	readyOnce sync.Once

	mu       sync.Mutex
	problems []string
	onEdit   func(lsp.WorkspaceEdit) bool
}

// Connect attaches to the server of a project and starts it when needed. It
// returns when the index can answer. changed is the time of the newest change
// in the project.
func Connect(ctx context.Context, root string, changed time.Time, progress io.Writer) (*Session, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	home, err := cfg.Home()
	if err != nil {
		return nil, err
	}
	eulaPath, hash, err := EULA(home)
	if err != nil {
		return nil, err
	}
	if cfg.AcceptedEULA != hash {
		return nil, fmt.Errorf("the JetBrains agreement of this server is not accepted; a person must read %s and then run: goide setup --accept-eula", eulaPath)
	}
	state, err := StateDir(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(state, rootFile), []byte(root), 0o600); err != nil {
		return nil, err
	}

	s := &Session{exited: make(chan struct{}), ready: make(chan struct{}), log: filepath.Join(state, "router.log")}
	// When calls race to start the server, the router starts one for each of
	// them, and the extra ones hang. The lock is free again as soon as the
	// server answers, so calls to a warm server hardly wait.
	unlock, err := lock(ctx, filepath.Join(state, "start.lock"))
	if err != nil {
		return nil, err
	}
	defer unlock()
	// A file and not a pipe: the server outlives this process and can inherit it.
	logFile, err := os.OpenFile(s.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	if info, err := logFile.Stat(); err == nil {
		s.logPos = info.Size()
	}

	idle := os.Getenv("GOIDE_IDLE_TIMEOUT")
	if idle == "" {
		idle = "30m"
	}
	s.cmd = exec.Command(filepath.Join(home, "bin", "lsp-router"),
		"--server-launcher", filepath.Join(home, "bin", "intellij-server"),
		"--system-path", state,
		"--idle-timeout", idle,
		"--workspace-id", "goide:"+root,
		"--", "--eula", hash, "--data-sharing", "none")
	s.cmd.Dir = root
	s.cmd.Stderr = logFile
	stdin, err := s.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := s.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := s.cmd.Start(); err != nil {
		return nil, err
	}
	s.stdin = stdin
	s.client = lsp.NewClient(stdout, stdin, s.handle)
	go func() {
		<-s.client.Done()
		_ = s.cmd.Wait()
		close(s.exited)
	}()

	if err := s.initialize(ctx, root, state, progress, unlock); err != nil {
		err = s.explain(err)
		s.Close()
		return nil, err
	}
	if wait := settleTime - time.Since(changed); wait > 0 {
		time.Sleep(min(wait, settleTime))
	}
	return s, nil
}

func (s *Session) initialize(ctx context.Context, root, state string, progress io.Writer, started func()) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	slow := time.AfterFunc(3*time.Second, func() {
		fmt.Fprintf(progress, "goide: starting GoLand for %s; the first run indexes the project and can take minutes\n", root)
	})
	defer slow.Stop()

	uri := lsp.URI(root)
	params := map[string]any{
		"processId":        os.Getpid(),
		"clientInfo":       map[string]string{"name": "goide"},
		"rootUri":          uri,
		"rootPath":         root,
		"workspaceFolders": []map[string]string{{"uri": uri, "name": filepath.Base(root)}},
		"capabilities": map[string]any{
			"window": map[string]any{"workDoneProgress": true},
			"workspace": map[string]any{
				"applyEdit":     true,
				"configuration": true,
				"workspaceEdit": map[string]any{"documentChanges": true},
			},
			"textDocument": map[string]any{
				"hover":         map[string]any{"contentFormat": []string{"markdown"}},
				"rename":        map[string]any{"prepareSupport": true},
				"diagnostic":    map[string]any{},
				"callHierarchy": map[string]any{},
				"typeHierarchy": map[string]any{},
				"codeAction": map[string]any{"codeActionLiteralSupport": map[string]any{
					"codeActionKind": map[string]any{"valueSet": []string{"quickfix"}},
				}},
			},
		},
		"initializationOptions": map[string]any{"indexDir": state},
	}
	if err := s.client.Call(ctx, "initialize", params, nil); err != nil {
		return err
	}
	started()
	if err := s.client.Notify("initialized", struct{}{}); err != nil {
		return err
	}
	select {
	case <-s.ready:
		return nil
	case <-s.client.Done():
		return lsp.ErrClosed
	case <-ctx.Done():
		return fmt.Errorf("the project is not indexed yet: %w", ctx.Err())
	}
}

func (s *Session) handle(method string, params json.RawMessage) any {
	switch method {
	case "intellij/ready-for-test":
		s.readyOnce.Do(func() { close(s.ready) })
	case "intellij/workspaceImportState":
		var p struct {
			Folders []struct {
				FolderURI string `json:"folderUri"`
				Status    string `json:"status"`
			} `json:"folders"`
			Phase string `json:"phase"`
		}
		if json.Unmarshal(params, &p) == nil && p.Phase == "FINISHED" {
			for _, f := range p.Folders {
				if f.Status != "SUCCESS" {
					s.addProblem(fmt.Sprintf("import of %s ended with %s; results can be incomplete", lsp.Path(f.FolderURI), f.Status))
				}
			}
		}
	case "intellij/importLog":
		var p struct {
			Message string `json:"message"`
			Failed  bool   `json:"failed"`
		}
		if json.Unmarshal(params, &p) == nil && p.Failed {
			s.addProblem(strings.TrimSpace(p.Message))
		}
	case "workspace/configuration":
		var p struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(params, &p)
		return make([]any, len(p.Items))
	case "workspace/applyEdit":
		var p struct {
			Edit lsp.WorkspaceEdit `json:"edit"`
		}
		s.mu.Lock()
		onEdit := s.onEdit
		s.mu.Unlock()
		applied := onEdit != nil && json.Unmarshal(params, &p) == nil && onEdit(p.Edit)
		return map[string]bool{"applied": applied}
	case "intellij/showConflicts":
		return map[string]string{"decision": "cancel"}
	}
	return nil
}

func (s *Session) addProblem(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.problems = append(s.problems, text)
}

// Problems lists what went wrong while the server imported the project.
func (s *Session) Problems() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.problems...)
}

// OnEdit sets the function that receives the edits of server commands. It
// returns whether it applied the edit.
func (s *Session) OnEdit(f func(lsp.WorkspaceEdit) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onEdit = f
}

// Call sends one request.
func (s *Session) Call(ctx context.Context, method string, params, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return s.explain(s.client.Call(ctx, method, params, out))
}

// explain adds the reason why the server stopped.
func (s *Session) explain(err error) error {
	if !errors.Is(err, lsp.ErrClosed) {
		return err
	}
	select {
	case <-s.exited:
	case <-time.After(3 * time.Second):
		return err
	}
	if s.cmd.ProcessState.ExitCode() == licenseExitCode {
		return errors.New("the GoLand server refused to run for a licensing reason. Preview builds expire 30 days after their release; to install the latest one, run: goide setup")
	}
	detail := ""
	if data, rerr := os.ReadFile(s.log); rerr == nil && int64(len(data)) > s.logPos {
		data = data[s.logPos:]
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		detail = "\n" + strings.Join(lines[max(0, len(lines)-10):], "\n")
	}
	return fmt.Errorf("%w (%s, log: %s)%s", err, s.cmd.ProcessState, s.log, detail)
}

// Close detaches from the server, which keeps running for the next call.
func (s *Session) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = s.client.Call(ctx, "shutdown", nil, nil)
	_ = s.client.Notify("exit", nil)
	_ = s.stdin.Close()
	select {
	case <-s.exited:
	case <-time.After(time.Second):
		_ = s.cmd.Process.Kill()
	}
}
