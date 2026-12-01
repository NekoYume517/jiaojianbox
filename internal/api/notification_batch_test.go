package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/NekoYume517/jiaojianbox/internal/store"
)

func TestNotificationWindowGroupsConversationAndDefersUntilQuiet(t *testing.T) {
	s := testServer(t)
	token, user := login(t, s, "window")
	var calls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body Object
		json.NewDecoder(r.Body).Decode(&body)
		parts := objects(body["messages"])
		content := objects(object(parts[len(parts)-1])["content"])
		packet := decodeObject(str(object(content[0]), "text"))
		messages := objects(packet["MESSAGES"])
		if len(messages) != 2 && len(messages) != 1 {
			t.Errorf("expected both window messages in one request: %v", packet)
		}
		items := []Object{}
		for _, message := range messages {
			items = append(items, Object{"id": str(message, "id"), "classification": "chatting", "confidence": .9, "requirements": []any{}, "summary": "合并完成"})
		}
		writeJSON(w, 200, textCompletion(store.JSON(Object{"items": items})))
	}))
	defer upstream.Close()
	call(t, s, "PUT", "/api/settings/llm", token, Object{"base_url": upstream.URL, "model": "fixture", "auto_analyze": true})
	ingest := func(chat, external string) Object {
		code, message := call(t, s, "POST", "/api/messages", token, Object{"source": "wechat", "account_id": "wx", "conversation_id": chat, "external_id": external, "text": "提交作业 " + external, "sent_at": "2026-11-17T12:00:00+08:00"})
		if code != 201 {
			t.Fatal(message)
		}
		return message
	}
	first := ingest("one", "first")
	second := ingest("one", "second")
	other := ingest("other", "other")
	if str(first, "analysis_batch_id") != str(second, "analysis_batch_id") || str(first, "analysis_batch_id") == str(other, "analysis_batch_id") {
		t.Fatal("window is not isolated by conversation")
	}
	before := num(firstRow(t, s, "SELECT ready_at FROM analysis_batches WHERE id=?", str(first, "analysis_batch_id")), "ready_at")
	time.Sleep(50 * time.Millisecond)
	ingest("one", "third")
	after := num(firstRow(t, s, "SELECT ready_at FROM analysis_batches WHERE id=?", str(first, "analysis_batch_id")), "ready_at")
	if after <= before || calls != 0 {
		t.Fatal("new message did not extend quiet window", before, after, calls)
	}
	exec(context.Background(), s.Store.DB, "DELETE FROM analysis_batch_items WHERE message_id=(SELECT id FROM messages WHERE user_id=? AND json_extract(payload,'$.external_id')='third')", user)
	exec(context.Background(), s.Store.DB, "UPDATE analysis_batches SET ready_at=0")
	s.wakeNotificationWorker()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && calls < 2 {
		time.Sleep(20 * time.Millisecond)
	}
	if calls != 2 {
		t.Log(firstRow(t, s, "SELECT * FROM agent_runs"))
		t.Fatal("expected one request for each conversation", calls, firstRow(t, s, "SELECT * FROM analysis_batches"))
	}
	for time.Now().Before(deadline) {
		_, snapshot := call(t, s, "GET", "/api/snapshot", token, nil)
		complete := 0
		for _, m := range objects(snapshot["messages"]) {
			if str(m, "external_id") != "third" && len(object(m["analysis"])) > 0 {
				complete++
			}
		}
		if complete == 3 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("window results did not settle")
}

func TestNotificationWindowAppendsSameTaskOnce(t *testing.T) {
	s := testServer(t)
	token, _ := login(t, s, "window-append")
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body Object
		json.NewDecoder(r.Body).Decode(&body)
		messages := objects(body["messages"])
		parts := objects(object(messages[len(messages)-1])["content"])
		packet := decodeObject(str(object(parts[0]), "text"))
		tasks := objects(packet["USER_TASKS"])
		if len(tasks) == 0 {
			t.Fatal("existing task missing")
		}
		items := []Object{}
		for _, message := range objects(packet["MESSAGES"]) {
			items = append(items, Object{"id": str(message, "id"), "classification": "actionable", "confidence": .96, "title": str(tasks[0], "title"), "duplicate": true, "duplicate_of": str(tasks[0], "id"), "submit_url": "https://upload.example/submit", "requirements": []any{}, "summary": "已合并任务与链接"})
		}
		writeJSON(w, 200, textCompletion(store.JSON(Object{"items": items})))
	}))
	defer upstream.Close()
	call(t, s, "PUT", "/api/settings/llm", token, Object{"base_url": upstream.URL, "model": "fixture", "auto_analyze": true})
	var batchID string
	for index, text := range []string{"请提交 3D 建模作业", "收集入口 https://upload.example/submit"} {
		code, m := call(t, s, "POST", "/api/messages", token, Object{"source": "wechat", "account_id": "wx", "conversation_id": "class", "conversation_name": "班级群", "external_id": string(rune('a' + index)), "text": text, "sent_at": "2026-11-17T12:00:00+08:00"})
		if code != 201 {
			t.Fatal(m)
		}
		batchID = str(m, "analysis_batch_id")
		if index == 0 {
			code, created := call(t, s, "POST", "/api/tasks", token, Object{"title": "3D 建模作业", "source_message_id": str(m, "id")})
			if code != 201 {
				t.Fatal("create fixture task", code, created, m, firstRow(t, s, "SELECT id,user_id FROM messages"))
			}
		}
	}
	exec(context.Background(), s.Store.DB, "UPDATE analysis_batches SET ready_at=0 WHERE id=?", batchID)
	s.wakeNotificationWorker()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, snap := call(t, s, "GET", "/api/snapshot", token, nil)
		tasks := objects(snap["tasks"])
		if len(tasks) == 1 && str(tasks[0], "submit_url") == "https://upload.example/submit" {
			if len(objects(tasks[0]["source_messages"])) != 2 || calls != 1 {
				t.Fatal("window duplicated task or request", tasks, calls)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("window did not append same task", firstRow(t, s, "SELECT * FROM analysis_batches"), firstRow(t, s, "SELECT * FROM agent_runs"), firstRow(t, s, "SELECT id,user_id FROM messages"))
}

func TestNotificationWindowDoesNotCreateTasksForSupplements(t *testing.T) {
	s := testServer(t)
	token, user := login(t, s, "window-supplements")
	parentID := store.ID()
	imageID := store.ID()
	linkID := store.ID()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		items := []Object{
			{"id": parentID, "classification": "actionable", "confidence": .96, "title": "提交课程报告", "summary": "建立课程报告待办", "requirements": []any{}},
			{"id": imageID, "parent_id": parentID, "classification": "actionable", "confidence": .96, "title": "核对报告封面", "summary": "补充报告封面", "requirements": []any{}},
			{"id": linkID, "parent_id": parentID, "classification": "actionable", "confidence": .96, "title": "报告提交链接", "summary": "补充提交入口", "submit_url": "https://upload.example/report", "requirements": []any{}},
		}
		writeJSON(w, 200, textCompletion(store.JSON(Object{"items": items})))
	}))
	defer upstream.Close()
	call(t, s, "PUT", "/api/settings/llm", token, Object{"base_url": upstream.URL, "model": "fixture", "auto_analyze": true})
	batch := Object{"id": store.ID(), "user_id": user, "source": "wechat", "account_id": "wx", "conversation_id": "class"}
	batch["session_id"] = s.ensureConversationSession(context.Background(), s.Store.DB, user, batch, 262144)
	for _, id := range []string{parentID, imageID, linkID} {
		message := Object{"id": id, "source": "wechat", "account_id": "wx", "conversation_id": "class", "text": "课程报告消息", "sent_at": store.Now(), "created_at": store.Now()}
		exec(context.Background(), s.Store.DB, "INSERT INTO messages(id,user_id,payload,created_at) VALUES(?,?,?,?)", id, user, store.JSON(message), message["created_at"])
	}
	exec(context.Background(), s.Store.DB, "INSERT INTO analysis_batches(id,user_id,source,account_id,conversation_id,session_id,latest_at,ready_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)", batch["id"], user, "wechat", "wx", "class", batch["session_id"], store.Now(), float64(0), store.Now(), store.Now())
	for _, id := range []string{parentID, imageID, linkID} {
		exec(context.Background(), s.Store.DB, "INSERT INTO analysis_batch_items(batch_id,message_id) VALUES(?,?)", batch["id"], id)
	}
	results := map[string]Object{}
	for _, item := range objects(decodeObject(`{"items":[{"id":"` + parentID + `","classification":"actionable","confidence":0.96,"title":"提交课程报告","summary":"建立课程报告待办"},{"id":"` + imageID + `","parent_id":"` + parentID + `","classification":"actionable","confidence":0.96,"title":"核对报告封面","summary":"补充报告封面"},{"id":"` + linkID + `","parent_id":"` + parentID + `","classification":"actionable","confidence":0.96,"title":"报告提交链接","summary":"补充提交入口","submit_url":"https://upload.example/report"}]}`)["items"]) {
		item["requirements"] = []any{}
		item["reminders"] = []any{}
		item["reminder_suggestions"] = []any{}
		results[str(item, "id")] = item
	}
	s.finishNotificationBatch(context.Background(), batch, results, map[string]bool{})
	tasks := objects(s.snapshot(context.Background(), user).(Object)["tasks"])
	if len(tasks) != 1 {
		t.Fatalf("supplements created extra tasks: %v", tasks)
	}
	if str(tasks[0], "title") != "提交课程报告" || str(tasks[0], "submit_url") != "https://upload.example/report" {
		t.Fatalf("parent task did not receive link: %v", tasks[0])
	}
	if len(objects(tasks[0]["source_messages"])) != 3 {
		t.Fatalf("supplements not linked to parent: %v", tasks[0])
	}
}

func notificationFailureFixture(t *testing.T, attempts int, batchState string, jobState string, runState string) (*Server, Object, Object) {
	t.Helper()
	s := testServer(t)
	_, user := login(t, s, "window-failure-"+store.ID())
	messageID := store.ID()
	batchID := store.ID()
	sessionID := "session-" + store.ID()
	now := store.Now()
	message := Object{"id": messageID, "source": "wechat", "account_id": "wx", "conversation_id": "class", "text": "需要分析的窗口消息", "sent_at": now, "created_at": now}
	exec(context.Background(), s.Store.DB, "INSERT INTO messages(id,user_id,payload,created_at) VALUES(?,?,?,?)", messageID, user, store.JSON(message), now)
	exec(context.Background(), s.Store.DB, `INSERT INTO analysis_batches(id,user_id,source,account_id,conversation_id,session_id,state,latest_at,ready_at,error,attempts,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		batchID, user, "wechat", "wx", "class", sessionID, batchState, now, timestamp()+3600, "", attempts, now, now)
	exec(context.Background(), s.Store.DB, "INSERT INTO analysis_batch_items(batch_id,message_id) VALUES(?,?)", batchID, messageID)
	exec(context.Background(), s.Store.DB, "INSERT INTO analysis_jobs(user_id,message_id,state,attempts,next_at,session_id,window_key) VALUES(?,?,?,?,?,?,?)", user, messageID, jobState, attempts, 0, sessionID, batchID)
	exec(context.Background(), s.Store.DB, "INSERT INTO agent_runs(id,user_id,session_id,source_message_id,state,payload,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)", "notification-batch-"+batchID, user, sessionID, "", runState, "{}", now, now)
	batch := first(query(context.Background(), s.Store.DB, "SELECT * FROM analysis_batches WHERE id=?", batchID))
	return s, batch, Object{"user": user, "message_id": messageID, "batch_id": batchID, "run_id": "notification-batch-" + batchID}
}

func TestNotificationWindowFailureStopsAfterAttemptLimit(t *testing.T) {
	s, batch, fixture := notificationFailureFixture(t, 1, "running", "batch", "running")
	s.handleNotificationWindowFailure(context.Background(), batch, errors.New("HTTP 410"))
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM analysis_batches WHERE id=?", fixture["batch_id"])), "state"); got != "collecting" {
		t.Fatalf("first failure should remain retryable, got %s", got)
	}
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM analysis_jobs WHERE message_id=?", fixture["message_id"])), "state"); got != "queued" {
		t.Fatalf("first failure should queue member jobs, got %s", got)
	}
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM agent_runs WHERE id=?", fixture["run_id"])), "state"); got != "queued" {
		t.Fatalf("first failure should queue retry run, got %s", got)
	}
	retrying := store.Payload(first(query(context.Background(), s.Store.DB, "SELECT payload FROM messages WHERE id=?", fixture["message_id"])))
	if !boolean(retrying, "analysis_pending") || str(retrying, "analysis_state") != "retrying" {
		t.Fatalf("first failure did not expose a retrying state: %#v", retrying)
	}

	exec(context.Background(), s.Store.DB, "UPDATE analysis_batches SET state='running',attempts=2 WHERE id=?", fixture["batch_id"])
	exec(context.Background(), s.Store.DB, "UPDATE analysis_jobs SET state='batch' WHERE message_id=?", fixture["message_id"])
	exec(context.Background(), s.Store.DB, "UPDATE agent_runs SET state='running' WHERE id=?", fixture["run_id"])
	batch = first(query(context.Background(), s.Store.DB, "SELECT * FROM analysis_batches WHERE id=?", fixture["batch_id"]))
	s.handleNotificationWindowFailure(context.Background(), batch, errors.New("HTTP 410"))
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM analysis_batches WHERE id=?", fixture["batch_id"])), "state"); got != "failed" {
		t.Fatalf("terminal batch state = %s", got)
	}
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM analysis_jobs WHERE message_id=?", fixture["message_id"])), "state"); got != "failed" {
		t.Fatalf("terminal job state = %s", got)
	}
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM agent_runs WHERE id=?", fixture["run_id"])), "state"); got != "failed" {
		t.Fatalf("terminal run state = %s", got)
	}
	failed := store.Payload(first(query(context.Background(), s.Store.DB, "SELECT payload FROM messages WHERE id=?", fixture["message_id"])))
	if boolean(failed, "analysis_pending") || str(failed, "analysis_state") != "failed" || str(failed, "analysis_error") == "" {
		t.Fatalf("terminal failure still looks pending in the UI: %#v", failed)
	}
}

func TestReconcileNotificationWindowFailuresRepairsLegacyQueuedRows(t *testing.T) {
	s, _, fixture := notificationFailureFixture(t, notificationBatchMaxAttempts, "failed", "queued", "queued")
	s.reconcileNotificationWindowFailures(context.Background())
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM analysis_jobs WHERE message_id=?", fixture["message_id"])), "state"); got != "failed" {
		t.Fatalf("legacy queued batch job was not repaired: %s", got)
	}
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM agent_runs WHERE id=?", fixture["run_id"])), "state"); got != "failed" {
		t.Fatalf("legacy queued batch run was not repaired: %s", got)
	}
	repaired := store.Payload(first(query(context.Background(), s.Store.DB, "SELECT payload FROM messages WHERE id=?", fixture["message_id"])))
	if boolean(repaired, "analysis_pending") || str(repaired, "analysis_state") != "failed" || str(repaired, "analysis_error") == "" {
		t.Fatalf("legacy batch still looks pending in the UI: %#v", repaired)
	}
}

func TestNotificationWindowFailureFinalizesLargeWindow(t *testing.T) {
	s := testServer(t)
	_, user := login(t, s, "window-failure-large")
	batchID := store.ID()
	sessionID := "session-" + store.ID()
	now := store.Now()
	exec(context.Background(), s.Store.DB, `INSERT INTO analysis_batches(id,user_id,source,account_id,conversation_id,session_id,state,latest_at,ready_at,error,attempts,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		batchID, user, "wechat", "wx", "large-class", sessionID, "running", now, float64(0), "", notificationBatchMaxAttempts, now, now)
	exec(context.Background(), s.Store.DB, `INSERT INTO agent_runs(id,user_id,session_id,source_message_id,state,payload,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		"notification-batch-"+batchID, user, sessionID, "", "running", "{}", now, now)
	for index := 0; index < 128; index++ {
		messageID := store.ID()
		message := Object{"id": messageID, "source": "wechat", "account_id": "wx", "conversation_id": "large-class", "text": "批量消息", "sent_at": now, "created_at": now}
		exec(context.Background(), s.Store.DB, "INSERT INTO messages(id,user_id,payload,created_at) VALUES(?,?,?,?)", messageID, user, store.JSON(message), now)
		exec(context.Background(), s.Store.DB, "INSERT INTO analysis_batch_items(batch_id,message_id) VALUES(?,?)", batchID, messageID)
		exec(context.Background(), s.Store.DB, "INSERT INTO analysis_jobs(user_id,message_id,state,attempts,next_at,session_id,window_key) VALUES(?,?,?,?,?,?,?)", user, messageID, "batch", notificationBatchMaxAttempts, float64(0), sessionID, batchID)
	}
	batch := first(query(context.Background(), s.Store.DB, "SELECT * FROM analysis_batches WHERE id=?", batchID))
	s.handleNotificationWindowFailure(context.Background(), batch, errors.New("HTTP 410"))
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM analysis_batches WHERE id=?", batchID)), "state"); got != "failed" {
		t.Fatalf("large batch did not reach terminal failure: %s", got)
	}
	states := query(context.Background(), s.Store.DB, "SELECT state,COUNT(*) AS total FROM analysis_jobs WHERE window_key=? GROUP BY state", batchID)
	if len(states) != 1 || str(states[0], "state") != "failed" || int(num(states[0], "total")) != 128 {
		t.Fatalf("large batch left non-terminal member jobs: %#v", states)
	}
	if got := str(first(query(context.Background(), s.Store.DB, "SELECT state FROM agent_runs WHERE id=?", "notification-batch-"+batchID)), "state"); got != "failed" {
		t.Fatalf("large batch run did not reach terminal failure: %s", got)
	}
	pending := first(query(context.Background(), s.Store.DB, `SELECT COUNT(*) AS total FROM messages
		WHERE json_extract(payload,'$.analysis_pending')=1
		AND id IN (SELECT message_id FROM analysis_batch_items WHERE batch_id=?)`, batchID))
	if got := int(num(pending, "total")); got != 0 {
		t.Fatalf("large terminal batch left %d messages marked pending", got)
	}
}

func TestStartupRepairsLegacyFailedBatchAfterInterruptPass(t *testing.T) {
	t.Setenv("JJB_REQUIRE_EMAIL", "false")
	t.Setenv("JJB_ALLOW_REGISTRATION", "true")
	t.Setenv("JJB_ALLOW_PRIVATE_UPSTREAMS", "true")
	t.Setenv("JJB_BOOTSTRAP_ADMIN_USERNAME", "")
	t.Setenv("JJB_MASTER_KEY", "")
	root := t.TempDir()
	assets := fstest.MapFS{"index.html": {Data: []byte("<html>交件箱</html>")}}

	firstStore, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(firstStore, assets, "test")
	if err != nil {
		t.Fatal(err)
	}
	_, user := login(t, s, "startup-window-repair")
	messageID := store.ID()
	batchID := store.ID()
	sessionID := "session-" + store.ID()
	now := store.Now()
	message := Object{"id": messageID, "source": "wechat", "account_id": "wx", "conversation_id": "legacy-class", "text": "旧数据库消息", "sent_at": now, "created_at": now, "analysis_pending": true, "analysis_state": "running"}
	exec(context.Background(), s.Store.DB, "INSERT INTO messages(id,user_id,payload,created_at) VALUES(?,?,?,?)", messageID, user, store.JSON(message), now)
	exec(context.Background(), s.Store.DB, `INSERT INTO analysis_batches(id,user_id,source,account_id,conversation_id,session_id,state,latest_at,ready_at,error,attempts,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		batchID, user, "wechat", "wx", "legacy-class", sessionID, "failed", now, float64(0), notificationWindowFailedText, notificationBatchMaxAttempts, now, now)
	exec(context.Background(), s.Store.DB, "INSERT INTO analysis_batch_items(batch_id,message_id) VALUES(?,?)", batchID, messageID)
	exec(context.Background(), s.Store.DB, "INSERT INTO analysis_jobs(user_id,message_id,state,attempts,next_at,session_id,window_key) VALUES(?,?,?,?,?,?,?)", user, messageID, "queued", notificationBatchMaxAttempts, float64(0), sessionID, batchID)
	exec(context.Background(), s.Store.DB, `INSERT INTO agent_runs(id,user_id,session_id,source_message_id,state,payload,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		"notification-batch-"+batchID, user, sessionID, "", "queued", "{}", now, now)
	s.Close()
	firstStore.Close()

	reopened, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := New(reopened, assets, "test")
	if err != nil {
		reopened.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		restarted.Close()
		reopened.Close()
	})
	if got := str(first(query(context.Background(), restarted.Store.DB, "SELECT state FROM analysis_jobs WHERE message_id=?", messageID)), "state"); got != "failed" {
		t.Fatalf("restart did not repair legacy queued job: %s", got)
	}
	if got := str(first(query(context.Background(), restarted.Store.DB, "SELECT state FROM agent_runs WHERE id=?", "notification-batch-"+batchID)), "state"); got != "failed" {
		t.Fatalf("restart did not repair interrupted batch run: %s", got)
	}
	repaired := store.Payload(first(query(context.Background(), restarted.Store.DB, "SELECT payload FROM messages WHERE id=?", messageID)))
	if boolean(repaired, "analysis_pending") || str(repaired, "analysis_state") != "failed" || str(repaired, "analysis_error") == "" {
		t.Fatalf("restart left legacy batch looking pending in the UI: %#v", repaired)
	}
}
