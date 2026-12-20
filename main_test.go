package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupTest(t *testing.T) {
	t.Helper()
	runtimeDir = filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(runtimeDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	dbPath = filepath.Join(runtimeDir, "chat.db")
	appHost = "https://inline-chat.example.com"
	uploadURL = "https://upload.example.com/api/upload"
	trustProxy = false
	adminPassword = "testpass123"
	adminSecret = []byte("0123456789abcdef0123456789abcdef")
	ipHashSalt = []byte("test-ip-salt-0123456789abcdef")
	sendLimiter.reset()
	loginLimiter.reset()
	msgCache = newMsgRing(ringCapacity)
	initMemoryAssets()
	initDB()
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})
}

func TestMsgRingOperations(t *testing.T) {
	r := newMsgRing(3)

	// 写入 5 条触发覆盖（保留 3, 4, 5）
	for i := int64(1); i <= 5; i++ {
		r.push(i, []byte(fmt.Sprintf(`{"id":%d}`, i)))
	}

	// latest(2) 命中环，返回 4, 5
	raws, ok := r.latest(2)
	if !ok || string(joinJSONArray(raws)) != `[{"id":4},{"id":5}]` {
		t.Fatalf("latest(2) = %s (ok=%v)", string(joinJSONArray(raws)), ok)
	}

	// latest(4) 超出当前环容量且已发生覆盖 -> 回源 DB
	if _, ok := r.latest(4); ok {
		t.Fatalf("expected latest(4) to miss ring after eviction")
	}

	// after(3, 10) 命中环 -> 4, 5
	raws, ok = r.after(3, 10)
	if !ok || string(joinJSONArray(raws)) != `[{"id":4},{"id":5}]` {
		t.Fatalf("after(3) = %s (ok=%v)", string(joinJSONArray(raws)), ok)
	}

	// after(5, 10) 已追平 -> 空数组且命中环
	raws, ok = r.after(5, 10)
	if !ok || len(raws) != 0 {
		t.Fatalf("after(5) expected empty hit, got len=%d ok=%v", len(raws), ok)
	}

	// after(1, 10) 早于 oldestID(3) -> 回源 DB
	if _, ok := r.after(1, 10); ok {
		t.Fatalf("expected after(1) to miss ring")
	}

	// before(5, 2) 命中环 -> 3, 4
	raws, ok = r.before(5, 2)
	if !ok || string(joinJSONArray(raws)) != `[{"id":3},{"id":4}]` {
		t.Fatalf("before(5,2) = %s (ok=%v)", string(joinJSONArray(raws)), ok)
	}

	// delete(4) 后再查 latest(2) -> 3, 5
	r.delete(4)
	raws, ok = r.latest(2)
	if !ok || string(joinJSONArray(raws)) != `[{"id":3},{"id":5}]` {
		t.Fatalf("after delete(4), latest(2) = %s (ok=%v)", string(joinJSONArray(raws)), ok)
	}
}

func TestSendStoresPlaintextIPAndUsesServerHeaders(t *testing.T) {
	setupTest(t)
	body := bytes.NewBufferString(`{"session_id":"s1","username":"alice","content":"hi","ua":"spoofed-ua","referer":"https://evil.example"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/send", body)
	req.Header.Set("User-Agent", "RealBrowser/1.0")
	req.Header.Set("Referer", "https://real.example/page")
	w := httptest.NewRecorder()
	handleSend(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("send status=%d body=%s", w.Code, w.Body.String())
	}
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := m["ip"]; ok {
		t.Fatalf("JSON response leaked plaintext ip: %v", m["ip"])
	}
	if m["ua"] != "RealBrowser/1.0" {
		t.Fatalf("expected server UA, got %v", m["ua"])
	}
	if m["referer"] != "https://real.example/page" {
		t.Fatalf("expected server Referer, got %v", m["referer"])
	}
	var ip string
	if err := db.QueryRow("SELECT ip FROM messages WHERE id=1").Scan(&ip); err != nil || ip == "" {
		t.Fatalf("DB did not store plaintext ip: err=%v ip=%q", err, ip)
	}
}

func TestSendValidationAndMethodCheck(t *testing.T) {
	setupTest(t)

	w := httptest.NewRecorder()
	handleSend(w, httptest.NewRequest(http.MethodGet, "/api/send", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", w.Code)
	}

	w = httptest.NewRecorder()
	handleSend(w, httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(`{"username":"alice","content":"   "}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty content, got %d", w.Code)
	}

	longContent := strings.Repeat("a", maxContentRunes+1)
	w = httptest.NewRecorder()
	handleSend(w, httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(`{"username":"alice","content":"`+longContent+`"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized content, got %d", w.Code)
	}
}

func TestMessagesLimitClamping(t *testing.T) {
	setupTest(t)
	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		handleSend(w, httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(`{"session_id":"s1","username":"alice","content":"msg"}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("seed send failed: %d", w.Code)
		}
	}

	w := httptest.NewRecorder()
	handleMessages(w, httptest.NewRequest(http.MethodGet, "/api/messages?limit=-1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d", w.Code)
	}
	var msgs []Message
	if err := json.Unmarshal(w.Body.Bytes(), &msgs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected limit=-1 clamped to 1, got %d", len(msgs))
	}
}

func TestAdminDisabledWhenPasswordEmpty(t *testing.T) {
	setupTest(t)
	adminPassword = ""

	w := httptest.NewRecorder()
	handleAdminLogin(w, httptest.NewRequest(http.MethodPost, "/api/admin/login", bytes.NewBufferString(`{"password":""}`)))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when admin disabled, got %d", w.Code)
	}
}

func TestAnnouncementAndDeleteMessage(t *testing.T) {
	setupTest(t)

	handleSend(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/send",
		bytes.NewBufferString(`{"session_id":"s3","username":"carol","content":"hello"}`)))

	ok := httptest.NewRecorder()
	handleAdminLogin(ok, httptest.NewRequest(http.MethodPost, "/api/admin/login",
		bytes.NewBufferString(`{"password":"testpass123"}`)))
	if ok.Code != http.StatusOK {
		t.Fatalf("login failed: %d", ok.Code)
	}
	var lr map[string]string
	_ = json.Unmarshal(ok.Body.Bytes(), &lr)
	token := lr["token"]
	if token == "" {
		t.Fatalf("missing token")
	}

	setReq := httptest.NewRequest(http.MethodPost, "/api/admin/announcement", bytes.NewBufferString(`{"text":"welcome!"}`))
	setReq.Header.Set("Authorization", "Bearer "+token)
	setRec := httptest.NewRecorder()
	adminAuth(handleAdminAnnouncement)(setRec, setReq)
	if setRec.Code != http.StatusOK {
		t.Fatalf("set announcement got %d", setRec.Code)
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/api/admin/messages?id=1", nil)
	delReq.Header.Set("Authorization", "Bearer "+token)
	delRec := httptest.NewRecorder()
	adminAuth(handleAdminMessages)(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete got %d body=%s", delRec.Code, delRec.Body.String())
	}

	// 验证环形缓冲区已同步删除该消息
	listRec := httptest.NewRecorder()
	handleMessages(listRec, httptest.NewRequest(http.MethodGet, "/api/messages?limit=10", nil))
	if strings.TrimSpace(listRec.Body.String()) != "[]" {
		t.Fatalf("expected empty list after delete, got %s", listRec.Body.String())
	}

	delReq2 := httptest.NewRequest(http.MethodDelete, "/api/admin/messages?id=1", nil)
	delReq2.Header.Set("Authorization", "Bearer "+token)
	delRec2 := httptest.NewRecorder()
	adminAuth(handleAdminMessages)(delRec2, delReq2)
	if delRec2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on second delete, got %d", delRec2.Code)
	}
}

func TestPollWakesOnSendAndExitsOnCancel(t *testing.T) {
	setupTest(t)

	pollDone := make(chan []Message, 1)
	go func() {
		rec := httptest.NewRecorder()
		handlePoll(rec, httptest.NewRequest(http.MethodGet, "/api/poll?after_id=0&timeout=30", nil))
		var msgs []Message
		_ = json.Unmarshal(rec.Body.Bytes(), &msgs)
		pollDone <- msgs
	}()

	time.Sleep(80 * time.Millisecond)
	handleSend(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/send",
		bytes.NewBufferString(`{"session_id":"s2","username":"bob","content":"wake"}`)))

	select {
	case msgs := <-pollDone:
		if len(msgs) != 1 || msgs[0].Content != "wake" {
			t.Fatalf("unexpected poll msgs: %+v", msgs)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("poll did not wake on send")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/api/poll?after_id=1&timeout=30", nil).WithContext(ctx)
		handlePoll(httptest.NewRecorder(), req)
		close(cancelDone)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-cancelDone:
	case <-time.After(1 * time.Second):
		t.Fatalf("poll did not exit promptly after context cancel")
	}
}

func TestMemoryAssetETag(t *testing.T) {
	setupTest(t)
	h := handleMemoryAsset("widget.js")

	rec1 := httptest.NewRecorder()
	h(rec1, httptest.NewRequest(http.MethodGet, "/widget.js", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec1.Code)
	}
	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("missing ETag header")
	}

	req2 := httptest.NewRequest(http.MethodGet, "/widget.js", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	h(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec2.Code)
	}
}
