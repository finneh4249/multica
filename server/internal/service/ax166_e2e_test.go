package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	agentpkg "github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const ax166OpenclawScript = `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo 'openclaw 2026.5.5 ax166e2e'
  exit 0
fi
python3 - "$FAKE_MODE" <<'PY'
import json, sys
mode = sys.argv[1]
if mode == "missing":
    print(json.dumps({"runId": "e2e", "status": "error", "result": {}}))
    raise SystemExit(0)
text = "界" * 200000 if mode == "large" else "OpenClaw small answer."
payload = {
    "payloads": [{"text": text}],
    "meta": {
        "durationMs": 60954,
        "agentMeta": {
            "sessionId": "gateway-e2e",
            "model": "test-model",
            "usage": {"input": 10, "output": 5},
            "systemPromptReport": "transport metadata" * 2000,
        },
    },
}
print(json.dumps({"runId": "e2e", "status": "ok", "summary": "completed", "result": payload}, ensure_ascii=False))
PY
`

const ax166OpencodeScript = `#!/bin/sh
if [ "$1" = "export" ] || [ "$1" = "session" ]; then
  printf '%s' '{"info":{"id":"ses_e2e"},"messages":[]}'
  exit 0
fi
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/^{"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"mcpCapabilities":{"http":true,"sse":false}}}}\n' "$id" ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"ses_e2e","configOptions":[]}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      if [ "$FAKE_MODE" != "missing" ]; then
        python3 - "$FAKE_MODE" <<'PY'
import json, sys
mode = sys.argv[1]
text = "界" * 200000 if mode == "large" else "OpenCode small answer."
print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses_e2e","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":text}}}}, ensure_ascii=False))
PY
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id" ;;
  esac
done
`

type ax166RuntimeResult struct {
	status string
	output string
	errMsg string
}

type ax166Runtime struct {
	name string
	run  func(t *testing.T, mode string) ax166RuntimeResult
}

func writeAX166Executable(t *testing.T, name, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func runAX166Agent(t *testing.T, provider string, cfg agentpkg.Config, opts agentpkg.ExecOptions) ax166RuntimeResult {
	t.Helper()
	backend, err := agentpkg.New(provider, cfg)
	if err != nil {
		t.Fatalf("create %s backend: %v", provider, err)
	}
	if opts.Cwd == "" {
		opts.Cwd = t.TempDir()
	}
	if opts.Timeout == 0 {
		opts.Timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := backend.Execute(ctx, "Return the result", opts)
	if err != nil {
		t.Fatalf("execute %s: %v", provider, err)
	}
	for range session.Messages {
	}
	select {
	case res := <-session.Result:
		return ax166RuntimeResult{status: res.Status, output: res.Output, errMsg: res.Error}
	case <-ctx.Done():
		t.Fatalf("%s did not finish: %v", provider, ctx.Err())
		return ax166RuntimeResult{}
	}
}

// TestAX166EndToEndRuntimeOutputDelivery walks the real runtime adapters into
// the server completion path for both supported runtimes: small results stay
// inline, oversized results become a verified attachment, and missing runtime
// output is a failure that the server also refuses to complete.
func TestAX166EndToEndRuntimeOutputDelivery(t *testing.T) {
	openclawBin := writeAX166Executable(t, "openclaw", ax166OpenclawScript)
	opencodeBin := writeAX166Executable(t, "opencode", ax166OpencodeScript)

	runtimes := []ax166Runtime{
		{name: "openclaw", run: func(t *testing.T, mode string) ax166RuntimeResult {
			return runAX166Agent(t, "openclaw", agentpkg.Config{
				ExecutablePath: openclawBin,
				Logger:         slog.Default(),
				Env:            map[string]string{"FAKE_MODE": mode},
			}, agentpkg.ExecOptions{OpenclawMode: "gateway"})
		}},
		{name: "opencode", run: func(t *testing.T, mode string) ax166RuntimeResult {
			return runAX166Agent(t, "opencode", agentpkg.Config{
				ExecutablePath: opencodeBin,
				CLIVersion:     "opencode v2.5.1",
				BuiltinRuntime: true,
				Logger:         slog.Default(),
				Env:            map[string]string{"FAKE_MODE": mode},
			}, agentpkg.ExecOptions{})
		}},
	}

	for _, rt := range runtimes {
		for _, tc := range []struct {
			mode string
			want string
		}{
			{mode: "small", want: "OpenClaw small answer."},
			{mode: "large", want: strings.Repeat("界", 200000)},
		} {
			if rt.name == "opencode" && tc.mode == "small" {
				tc.want = "OpenCode small answer."
			}
			t.Run(rt.name+"/"+tc.mode, func(t *testing.T) {
				d := newDeliveryFixture(t)
				store := &outputStoreFake{}
				d.s.OutputStorage = store
				task := d.runningTask(t, nil)

				res := rt.run(t, tc.mode)
				if res.status != "completed" || res.output != tc.want {
					t.Fatalf("runtime result: status=%q bytes=%d error=%q, want completed with %d bytes", res.status, len(res.output), res.errMsg, len(tc.want))
				}
				payload, _ := json.Marshal(protocol.TaskCompletedPayload{Output: res.output})
				_, transitioned, err := d.s.CompleteTaskWithTransition(context.Background(), task, payload, "", "", "", false, "", "")
				if err != nil || !transitioned {
					t.Fatalf("complete task: transitioned=%t err=%v", transitioned, err)
				}
				var content, authorType, authorID, source string
				if err := d.f.Pool.QueryRow(context.Background(),
					"SELECT content,author_type,author_id::text,source_task_id::text FROM comment WHERE source_task_id=$1", task,
				).Scan(&content, &authorType, &authorID, &source); err != nil {
					t.Fatal(err)
				}
				if authorType != "agent" || authorID != d.agentID || source != util.UUIDToString(task) {
					t.Fatalf("comment lost producer identity: type=%s author=%s source=%s", authorType, authorID, source)
				}
				attachments, err := d.f.q.ListAttachmentsByIssue(context.Background(), db.ListAttachmentsByIssueParams{
					IssueID: d.source, WorkspaceID: parseTestUUID(t, d.f.WorkspaceID),
				})
				if err != nil {
					t.Fatal(err)
				}
				if tc.mode == "small" {
					if content != tc.want || len(attachments) != 0 {
						t.Fatalf("small result was not inline: content_runes=%d attachments=%d", utf8.RuneCountInString(content), len(attachments))
					}
				} else {
					if len(attachments) != 1 || utf8.RuneCountInString(content) > 2000 {
						t.Fatalf("large result was not summarised with one attachment: summary_runes=%d attachments=%d", utf8.RuneCountInString(content), len(attachments))
					}
					a := attachments[0]
					if a.UploaderID != parseTestUUID(t, d.agentID) || store.objects[store.KeyFromURL(a.Url)] != tc.want {
						t.Fatal("attachment did not preserve producer identity and exact bytes")
					}
					if !strings.Contains(content, util.AttachmentDownloadPath(util.UUIDToString(a.ID))) {
						t.Fatal("summary does not link its attachment")
					}
				}
				t.Logf("runtime=%s mode=%s delivered_runes=%d attachments=%d verified=true", rt.name, tc.mode, utf8.RuneCountInString(tc.want), len(attachments))
			})
		}

		t.Run(rt.name+"/missing", func(t *testing.T) {
			d := newDeliveryFixture(t)
			d.s.OutputStorage = &outputStoreFake{}
			task := d.runningTask(t, nil)
			res := rt.run(t, "missing")
			if res.status == "completed" || res.output != "" || res.errMsg == "" {
				t.Fatalf("missing output was reported as success: %+v", res)
			}
			// Even if an old daemon sent a failed Gateway envelope as a completed
			// result, the server boundary must refuse to commit the completion.
			payload, _ := json.Marshal(protocol.TaskCompletedPayload{Output: `{"runId":"e2e","status":"error","result":{}}`})
			_, transitioned, err := d.s.CompleteTaskWithTransition(context.Background(), task, payload, "", "", "", false, "", "")
			if err == nil || transitioned {
				t.Fatalf("server accepted failed runtime output: transitioned=%t err=%v", transitioned, err)
			}
			if n := d.f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND status='running'", task); n != 1 {
				t.Fatal("rejected completion did not leave the task retryable")
			}
			if n := d.f.Count(t, "SELECT count(*) FROM comment WHERE source_task_id=$1", task); n != 0 {
				t.Fatal("missing output posted a comment")
			}
			t.Logf("runtime=%s mode=missing status=%s error=%q server_rejected=true", rt.name, res.status, res.errMsg)
		})
	}
}

// TestAX166RecoveryReplayDoesNotDispatchOrDuplicate proves that replaying a
// retained result cannot start agents named in the old answer and cannot
// create a second comment or task.
func TestAX166RecoveryReplayDoesNotDispatchOrDuplicate(t *testing.T) {
	d := newDeliveryFixture(t)
	d.s.OutputStorage = &outputStoreFake{}
	dispatches := 0
	d.s.CommentTriggers = commentTriggerRecorder(func(_ context.Context, _ db.Issue, _ db.Comment) {
		dispatches++
	})
	body := "Recovered answer with a mention [@Agent](mention://agent/" + d.agentID + ")."
	payload, _ := json.Marshal(protocol.TaskCompletedPayload{Output: body})
	task := d.runningTask(t, testutil.Cols{
		"status": "completed", "completed_at": testutil.Raw("now()"), "result": payload,
	})
	first, err := d.s.RecoverIssueTaskOutput(context.Background(), d.source, task, false)
	if err != nil || !first.Created || first.CommentID == "" {
		t.Fatalf("recovery = %+v, err = %v", first, err)
	}
	if dispatches != 0 {
		t.Fatalf("recovery dispatched %d actions from the old answer", dispatches)
	}
	if n := d.f.Count(t, "SELECT count(*) FROM comment WHERE source_task_id=$1", task); n != 1 {
		t.Fatalf("comments after recovery = %d, want 1", n)
	}
	if n := d.f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", d.source); n != 1 {
		t.Fatalf("runs after recovery = %d, want only the original task", n)
	}
	var authorID string
	if err := d.f.Pool.QueryRow(context.Background(), "SELECT author_id::text FROM comment WHERE source_task_id=$1", task).Scan(&authorID); err != nil {
		t.Fatal(err)
	}
	if authorID != d.agentID {
		t.Fatalf("recovery comment author = %s, want original producer %s", authorID, d.agentID)
	}
	second, err := d.s.RecoverIssueTaskOutput(context.Background(), d.source, task, false)
	if err != nil || second.Created || second.CommentID != first.CommentID {
		t.Fatalf("replay = %+v, err = %v; want idempotent result", second, err)
	}
	if dispatches != 0 {
		t.Fatalf("replay dispatched %d actions", dispatches)
	}
	if n := d.f.Count(t, "SELECT count(*) FROM comment WHERE source_task_id=$1", task); n != 1 {
		t.Fatalf("comments after replay = %d, want 1", n)
	}
	if n := d.f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", d.source); n != 1 {
		t.Fatalf("runs after replay = %d, want only the original task", n)
	}
	t.Logf("recovery_dispatches=%d replay_dispatches=%d comments=1 tasks=1 comment_id=%s", 0, 0, first.CommentID)
}
