package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
)

//go:embed static
var staticFiles embed.FS

const (
	maxBodyBytes     = 16 << 10 // 16 KiB
	maxUsernameRunes = 32
	maxContentRunes  = 2000
	maxSessionLen    = 64
	maxMessageLimit  = 100
	defaultMsgLimit  = 20
	maxPollTimeout   = 55
	defaultPollSec   = 25
	ringCapacity     = 500
)

type memAsset struct {
	data        []byte
	etag        string
	contentType string
	cacheCtrl   string
}

var (
	appHost       string
	uploadURL     string
	corsOrigin    = "*"
	trustProxy    bool
	runtimeDir    = "./runtime"
	dbPath        = filepath.Join(runtimeDir, "chat.db")
	db            *sql.DB
	adminPassword string
	adminSecret   []byte
	ipHashSalt    []byte
	assetVersion  string
	assets        = make(map[string]memAsset)

	sendLimiter  = newRateLimiter(20, time.Minute)
	loginLimiter = newRateLimiter(5, time.Minute)
	msgCache     = newMsgRing(ringCapacity)
)

// --- 预序列化 JSON 环形缓冲区（热路径零 SQLite 读 + 零反射 Marshal） ---

type cachedMsg struct {
	id  int64
	raw []byte
}

type msgRing struct {
	mu      sync.RWMutex
	items   []cachedMsg
	head    int
	count   int
	evicted bool // 为 true 表示历史上有更早的消息未在环形缓冲区中
}

func newMsgRing(capacity int) *msgRing {
	return &msgRing{
		items: make([]cachedMsg, capacity),
	}
}

func (r *msgRing) reset() {
	r.mu.Lock()
	r.head = 0
	r.count = 0
	r.evicted = false
	for i := range r.items {
		r.items[i] = cachedMsg{}
	}
	r.mu.Unlock()
}

func (r *msgRing) at(i int) cachedMsg {
	return r.items[(r.head+i)%len(r.items)]
}

func (r *msgRing) push(id int64, raw []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	capN := len(r.items)
	if capN == 0 {
		return
	}
	if r.count == capN {
		r.items[r.head] = cachedMsg{id: id, raw: raw}
		r.head = (r.head + 1) % capN
		r.evicted = true
	} else {
		idx := (r.head + r.count) % capN
		r.items[idx] = cachedMsg{id: id, raw: raw}
		r.count++
	}
}

func (r *msgRing) loadInitial(msgs []Message, hasOlder bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.head = 0
	r.count = 0
	r.evicted = hasOlder
	capN := len(r.items)
	if capN == 0 {
		return
	}
	if len(msgs) > capN {
		msgs = msgs[len(msgs)-capN:]
		r.evicted = true
	}
	for i, m := range msgs {
		raw, err := json.Marshal(m)
		if err != nil {
			continue
		}
		r.items[i] = cachedMsg{id: m.ID, raw: raw}
		r.count++
	}
}

func (r *msgRing) delete(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pos := sort.Search(r.count, func(i int) bool {
		return r.at(i).id >= id
	})
	if pos >= r.count || r.at(pos).id != id {
		return
	}
	capN := len(r.items)
	for i := pos; i < r.count-1; i++ {
		dst := (r.head + i) % capN
		src := (r.head + i + 1) % capN
		r.items[dst] = r.items[src]
	}
	r.items[(r.head+r.count-1)%capN] = cachedMsg{}
	r.count--
}

// latest 返回最近 limit 条预序列化消息；ok=false 时需回源 SQLite
func (r *msgRing) latest(limit int) (raws [][]byte, ok bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.count < limit && r.evicted {
		return nil, false
	}
	n := limit
	if r.count < n {
		n = r.count
	}
	start := r.count - n
	out := make([][]byte, n)
	for i := 0; i < n; i++ {
		out[i] = r.at(start + i).raw
	}
	return out, true
}

// after 返回 id > afterID 的最多 limit 条预序列化消息；ok=false 时需回源 SQLite
func (r *msgRing) after(afterID int64, limit int) (raws [][]byte, ok bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.count == 0 {
		if !r.evicted {
			return nil, true
		}
		return nil, false
	}
	newestID := r.at(r.count - 1).id
	if afterID >= newestID {
		return nil, true
	}
	oldestID := r.at(0).id
	if afterID < oldestID && r.evicted {
		return nil, false
	}
	pos := sort.Search(r.count, func(i int) bool {
		return r.at(i).id > afterID
	})
	avail := r.count - pos
	if avail > limit {
		avail = limit
	}
	out := make([][]byte, avail)
	for i := 0; i < avail; i++ {
		out[i] = r.at(pos + i).raw
	}
	return out, true
}

// before 返回 id < beforeID 的最近 limit 条（按 id 升序）；ok=false 时需回源 SQLite
func (r *msgRing) before(beforeID int64, limit int) (raws [][]byte, ok bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	pos := sort.Search(r.count, func(i int) bool {
		return r.at(i).id >= beforeID
	})
	if pos < limit && r.evicted {
		return nil, false
	}
	n := limit
	if pos < n {
		n = pos
	}
	start := pos - n
	out := make([][]byte, n)
	for i := 0; i < n; i++ {
		out[i] = r.at(start + i).raw
	}
	return out, true
}

func joinJSONArray(raws [][]byte) []byte {
	if len(raws) == 0 {
		return []byte("[]")
	}
	total := 2 + len(raws) - 1
	for _, r := range raws {
		total += len(r)
	}
	buf := make([]byte, 0, total)
	buf = append(buf, '[')
	for i, r := range raws {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, r...)
	}
	buf = append(buf, ']')
	return buf
}

// --- 简单滑动窗口限流器 ---

type rateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	entries map[string][]time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		limit:   limit,
		window:  window,
		entries: make(map[string][]time.Time),
	}
}

func (rl *rateLimiter) allow(key string) bool {
	now := time.Now()
	cutoff := now.Add(-rl.window)

	rl.mu.Lock()
	defer rl.mu.Unlock()

	if len(rl.entries) > 4096 {
		for k, ts := range rl.entries {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(rl.entries, k)
			}
		}
	}

	timestamps := rl.entries[key]
	valid := timestamps[:0]
	for _, t := range timestamps {
		if t.After(cutoff) {
			valid = append(valid, t)
		}
	}
	if len(valid) >= rl.limit {
		rl.entries[key] = valid
		return false
	}
	rl.entries[key] = append(valid, now)
	return true
}

func (rl *rateLimiter) reset() {
	rl.mu.Lock()
	rl.entries = make(map[string][]time.Time)
	rl.mu.Unlock()
}

// --- 数据模型 ---

type Message struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id"`
	Username  string `json:"username"`
	Content   string `json:"content"`
	UA        string `json:"ua"`
	Referer   string `json:"referer"`
	IPHash    string `json:"ip_hash"`
	IP        string `json:"-"` // 明文 IP 仅落盘，绝不进公开 JSON 响应
	CreatedAt int64  `json:"created_at"`
}

// --- 初始化 ---

func initEnvironment() {
	appHost = strings.TrimRight(os.Getenv("APP_HOST"), "/")
	if appHost == "" {
		appHost = "http://localhost:8765"
		log.Println("Warning: APP_HOST not set, defaulting to", appHost)
	}

	uploadURL = strings.TrimRight(os.Getenv("UPLOAD_URL"), "/")

	if v := strings.TrimSpace(os.Getenv("CORS_ORIGIN")); v != "" {
		corsOrigin = v
	}

	tp := strings.TrimSpace(os.Getenv("TRUST_PROXY"))
	trustProxy = strings.EqualFold(tp, "true") || tp == "1"

	if err := os.MkdirAll(runtimeDir, 0755); err != nil {
		log.Fatal("Failed to create runtime directory:", err)
	}

	initMemoryAssets()

	if salt := os.Getenv("IP_HASH_SALT"); salt != "" {
		ipHashSalt = []byte(salt)
	} else {
		ipHashSalt = make([]byte, 32)
		if _, err := rand.Read(ipHashSalt); err != nil {
			log.Fatal("Failed to generate IP hash salt:", err)
		}
		log.Println("Warning: IP_HASH_SALT not set; generated ephemeral salt (IP hashes will change after restart)")
	}

	adminPassword = os.Getenv("ADMIN_PASSWORD")
	if adminPassword == "" {
		log.Println("INFO: ADMIN_PASSWORD not set -> admin endpoints are disabled")
	}
	adminSecret = make([]byte, 32)
	if _, err := rand.Read(adminSecret); err != nil {
		log.Fatal("Failed to generate admin secret:", err)
	}

	initDB()
}

func initMemoryAssets() {
	load := func(filename, contentType, cacheCtrl string) memAsset {
		raw, err := staticFiles.ReadFile("static/" + filename)
		if err != nil {
			log.Fatalf("Failed to read embedded static/%s: %v", filename, err)
		}
		replaced := strings.ReplaceAll(string(raw), "__API_HOST__", appHost)
		replaced = strings.ReplaceAll(replaced, "__UPLOAD_URL__", uploadURL)
		data := []byte(replaced)
		sum := sha256.Sum256(data)
		hash := hex.EncodeToString(sum[:])[:12]
		return memAsset{
			data:        data,
			etag:        fmt.Sprintf(`"%s"`, hash),
			contentType: contentType,
			cacheCtrl:   cacheCtrl,
		}
	}

	assets = map[string]memAsset{
		"loader.js": load("loader.js", "application/javascript; charset=utf-8", "public, max-age=3600"),
		"widget.js": load("widget.js", "application/javascript; charset=utf-8", "public, max-age=31536000, immutable"),
	}
	assetVersion = strings.Trim(assets["widget.js"].etag, `"`)
	log.Println("Asset version:", assetVersion)
}

func initDB() {
	var err error
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000", dbPath)
	db, err = sql.Open("sqlite3", dsn)
	if err != nil {
		log.Fatal("DB Open Error:", err)
	}
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		log.Fatal("DB Ping Error:", err)
	}

	query := `
	CREATE TABLE IF NOT EXISTS messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id TEXT NOT NULL DEFAULT '',
		username TEXT NOT NULL DEFAULT '',
		content TEXT NOT NULL DEFAULT '',
		ua TEXT NOT NULL DEFAULT '',
		referer TEXT NOT NULL DEFAULT '',
		ip_hash TEXT NOT NULL DEFAULT '',
		ip TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0
	);`
	if _, err := db.Exec(query); err != nil {
		log.Fatal("DB Init Error:", err)
	}

	var hasIP int
	if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name='ip'").Scan(&hasIP); err != nil {
		log.Fatal("DB PRAGMA Error:", err)
	}
	if hasIP == 0 {
		if _, err := db.Exec("ALTER TABLE messages ADD COLUMN ip TEXT NOT NULL DEFAULT ''"); err != nil {
			log.Fatal("DB Migrate ip Error:", err)
		}
		log.Println("Migrated: added column messages.ip")
	}

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS announcement (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		text TEXT NOT NULL DEFAULT '',
		updated_at INTEGER NOT NULL DEFAULT 0
	);`); err != nil {
		log.Fatal("DB announcement Error:", err)
	}
	if _, err := db.Exec("INSERT OR IGNORE INTO announcement (id, text, updated_at) VALUES (1, '', 0)"); err != nil {
		log.Fatal("DB announcement seed Error:", err)
	}

	warmupRingBuffer()
}

func warmupRingBuffer() {
	// 多查 1 条用来判断库里是否还有超出环形缓冲区容量的更早消息
	rows, err := db.Query(
		"SELECT id, session_id, username, content, ua, referer, ip_hash, COALESCE(ip,'') AS ip, created_at FROM messages ORDER BY id DESC LIMIT ?",
		ringCapacity+1,
	)
	if err != nil {
		log.Println("Warning: warmupRingBuffer failed:", err)
		msgCache.reset()
		return
	}
	defer rows.Close()

	msgs, err := scanMessages(rows)
	if err != nil {
		log.Println("Warning: warmupRingBuffer scan failed:", err)
		msgCache.reset()
		return
	}
	hasOlder := len(msgs) > ringCapacity
	if hasOlder {
		msgs = msgs[:ringCapacity]
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	msgCache.loadInitial(msgs, hasOlder)
}

// --- 工具函数 ---

func getClientIP(r *http.Request) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

func hashIP(ip string) string {
	mac := hmac.New(sha256.New, ipHashSalt)
	mac.Write([]byte(ip))
	return hex.EncodeToString(mac.Sum(nil))[:8]
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}

func enableCors(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", corsOrigin)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRawJSON(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

// --- 静态资源（纯内存 + ETag） ---

func handleMemoryAsset(filename string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		enableCors(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		asset, ok := assets[filename]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", asset.contentType)
		w.Header().Set("Cache-Control", asset.cacheCtrl)
		w.Header().Set("ETag", asset.etag)
		if r.Header.Get("If-None-Match") == asset.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write(asset.data)
	}
}

// --- 公开消息 API ---

func scanMessages(rows *sql.Rows) ([]Message, error) {
	msgs := make([]Message, 0)
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Username, &m.Content, &m.UA, &m.Referer, &m.IPHash, &m.IP, &m.CreatedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return msgs, nil
}

func handleMessages(w http.ResponseWriter, r *http.Request) {
	enableCors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	limit := defaultMsgLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if l, err := strconv.Atoi(raw); err == nil {
			limit = l
		}
	}
	if limit < 1 {
		limit = 1
	} else if limit > maxMessageLimit {
		limit = maxMessageLimit
	}

	var afterID int64
	if a, err := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64); err == nil && a > 0 {
		afterID = a
	}
	var beforeID int64
	if b, err := strconv.ParseInt(r.URL.Query().Get("before_id"), 10, 64); err == nil && b > 0 {
		beforeID = b
	}

	// 热路径：优先从预序列化 Ring Buffer 零拷贝返回
	if afterID > 0 {
		if raws, ok := msgCache.after(afterID, limit); ok {
			writeRawJSON(w, http.StatusOK, joinJSONArray(raws))
			return
		}
	} else if beforeID > 0 {
		if raws, ok := msgCache.before(beforeID, limit); ok {
			writeRawJSON(w, http.StatusOK, joinJSONArray(raws))
			return
		}
	} else {
		if raws, ok := msgCache.latest(limit); ok {
			writeRawJSON(w, http.StatusOK, joinJSONArray(raws))
			return
		}
	}

	// 冷路径：超出环形缓冲区范围时回源 SQLite
	const selectCols = "SELECT id, session_id, username, content, ua, referer, ip_hash, COALESCE(ip,'') AS ip, created_at FROM messages "
	var (
		rows *sql.Rows
		err  error
	)
	if afterID > 0 {
		rows, err = db.QueryContext(r.Context(), selectCols+"WHERE id > ? ORDER BY id ASC LIMIT ?", afterID, limit)
	} else if beforeID > 0 {
		rows, err = db.QueryContext(r.Context(), selectCols+"WHERE id < ? ORDER BY id DESC LIMIT ?", beforeID, limit)
	} else {
		rows, err = db.QueryContext(r.Context(), selectCols+"ORDER BY id DESC LIMIT ?", limit)
	}
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	msgs, err := scanMessages(rows)
	if err != nil {
		http.Error(w, "database scan error", http.StatusInternalServerError)
		return
	}
	if afterID == 0 {
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}

	writeJSON(w, http.StatusOK, msgs)
}

func handleSend(w http.ResponseWriter, r *http.Request) {
	enableCors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rawIP := getClientIP(r)
	if !sendLimiter.allow(rawIP) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}

	var req struct {
		SessionID string `json:"session_id"`
		Username  string `json:"username"`
		Content   string `json:"content"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	username := strings.TrimSpace(req.Username)
	content := strings.TrimSpace(req.Content)
	sessionID := strings.TrimSpace(req.SessionID)

	if username == "" || utf8.RuneCountInString(username) > maxUsernameRunes {
		http.Error(w, "invalid username", http.StatusBadRequest)
		return
	}
	if content == "" || utf8.RuneCountInString(content) > maxContentRunes {
		http.Error(w, "invalid content", http.StatusBadRequest)
		return
	}
	if len(sessionID) > maxSessionLen {
		http.Error(w, "invalid session_id", http.StatusBadRequest)
		return
	}

	m := Message{
		SessionID: sessionID,
		Username:  username,
		Content:   content,
		UA:        truncateRunes(r.UserAgent(), 256),
		Referer:   truncateRunes(r.Header.Get("Referer"), 512),
		IPHash:    hashIP(rawIP),
		IP:        rawIP,
		CreatedAt: time.Now().Unix(),
	}

	res, err := db.ExecContext(
		r.Context(),
		"INSERT INTO messages (session_id, username, content, ua, referer, ip_hash, ip, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		m.SessionID, m.Username, m.Content, m.UA, m.Referer, m.IPHash, m.IP, m.CreatedAt,
	)
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	id, err := res.LastInsertId()
	if err != nil {
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	m.ID = id

	// 序列化一次后直接写入 Ring Buffer 并复用于响应体
	raw, err := json.Marshal(m)
	if err != nil {
		http.Error(w, "marshal error", http.StatusInternalServerError)
		return
	}
	msgCache.push(m.ID, raw)
	pollNotify()

	writeRawJSON(w, http.StatusOK, raw)
}

// --- 长轮询 ---

var (
	pollMu      sync.Mutex
	pollWaiters = make(map[chan struct{}]struct{})
)

func pollNotify() {
	pollMu.Lock()
	for ch := range pollWaiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	pollMu.Unlock()
}

func fetchMessagesAfterJSON(ctx context.Context, afterID int64, limit int) ([]byte, int, error) {
	if raws, ok := msgCache.after(afterID, limit); ok {
		return joinJSONArray(raws), len(raws), nil
	}
	rows, err := db.QueryContext(
		ctx,
		"SELECT id, session_id, username, content, ua, referer, ip_hash, COALESCE(ip,'') AS ip, created_at FROM messages WHERE id > ? ORDER BY id ASC LIMIT ?",
		afterID, limit,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, 0, err
	}
	data, err := json.Marshal(msgs)
	if err != nil {
		return nil, 0, err
	}
	return data, len(msgs), nil
}

func handlePoll(w http.ResponseWriter, r *http.Request) {
	enableCors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var afterID int64
	if a, err := strconv.ParseInt(r.URL.Query().Get("after_id"), 10, 64); err == nil && a > 0 {
		afterID = a
	}
	timeoutSec := defaultPollSec
	if t, err := strconv.Atoi(r.URL.Query().Get("timeout")); err == nil && t >= 1 && t <= maxPollTimeout {
		timeoutSec = t
	}

	ch := make(chan struct{}, 1)
	pollMu.Lock()
	pollWaiters[ch] = struct{}{}
	pollMu.Unlock()
	defer func() {
		pollMu.Lock()
		delete(pollWaiters, ch)
		pollMu.Unlock()
	}()

	data, count, err := fetchMessagesAfterJSON(r.Context(), afterID, maxMessageLimit)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	if count > 0 {
		writeRawJSON(w, http.StatusOK, data)
		return
	}

	timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timer.Stop()

	select {
	case <-r.Context().Done():
		return
	case <-ch:
		data, _, err = fetchMessagesAfterJSON(r.Context(), afterID, maxMessageLimit)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		writeRawJSON(w, http.StatusOK, data)
	case <-timer.C:
		writeRawJSON(w, http.StatusOK, []byte("[]"))
	}
}

func handleVersion(w http.ResponseWriter, r *http.Request) {
	enableCors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"version": assetVersion})
}

// --- 公告 ---

func getAnnouncement(ctx context.Context) (string, int64) {
	var text string
	var updatedAt int64
	if err := db.QueryRowContext(ctx, "SELECT text, updated_at FROM announcement WHERE id=1").Scan(&text, &updatedAt); err != nil {
		return "", 0
	}
	return text, updatedAt
}

func handleAnnouncement(w http.ResponseWriter, r *http.Request) {
	enableCors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	text, updatedAt := getAnnouncement(r.Context())
	writeJSON(w, http.StatusOK, map[string]interface{}{"text": text, "updated_at": updatedAt})
}

// --- Admin 鉴权与管理接口 ---

func issueAdminToken() string {
	exp := time.Now().Add(24 * time.Hour).Unix()
	mac := hmac.New(sha256.New, adminSecret)
	fmt.Fprintf(mac, "admin:%d", exp)
	sig := hex.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%d.%s", exp, sig)
}

func verifyAdminToken(token string) bool {
	if len(adminSecret) == 0 {
		return false
	}
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	mac := hmac.New(sha256.New, adminSecret)
	fmt.Fprintf(mac, "admin:%d", exp)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(parts[1]), []byte(expected))
}

func adminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		enableCors(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if adminPassword == "" {
			http.Error(w, "admin disabled", http.StatusForbidden)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		if !verifyAdminToken(token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	enableCors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if adminPassword == "" {
		http.Error(w, "admin disabled", http.StatusForbidden)
		return
	}
	if !loginLimiter.allow(getClientIP(r)) {
		http.Error(w, "too many login attempts", http.StatusTooManyRequests)
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Password), []byte(adminPassword)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": issueAdminToken()})
}

func handleAdminAnnouncement(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		text, updatedAt := getAnnouncement(r.Context())
		writeJSON(w, http.StatusOK, map[string]interface{}{"text": text, "updated_at": updatedAt})
	case http.MethodPost:
		var req struct {
			Text string `json:"text"`
		}
		if err := decodeJSONBody(w, r, &req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		text := truncateRunes(strings.TrimSpace(req.Text), maxContentRunes)
		now := time.Now().Unix()
		if _, err := db.ExecContext(r.Context(), "UPDATE announcement SET text=?, updated_at=? WHERE id=1", text, now); err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"text": text, "updated_at": now})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleAdminMessages(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		limit := 100
		if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l <= 500 {
			limit = l
		}
		rows, err := db.QueryContext(
			r.Context(),
			"SELECT id, session_id, username, content, ua, referer, ip_hash, COALESCE(ip,'') AS ip, created_at FROM messages ORDER BY id DESC LIMIT ?",
			limit,
		)
		if err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		type AdminMsg struct {
			ID        int64  `json:"id"`
			SessionID string `json:"session_id"`
			Username  string `json:"username"`
			Content   string `json:"content"`
			UA        string `json:"ua"`
			Referer   string `json:"referer"`
			IPHash    string `json:"ip_hash"`
			IP        string `json:"ip"`
			CreatedAt int64  `json:"created_at"`
		}
		msgs := make([]AdminMsg, 0)
		for rows.Next() {
			var m AdminMsg
			if err := rows.Scan(&m.ID, &m.SessionID, &m.Username, &m.Content, &m.UA, &m.Referer, &m.IPHash, &m.IP, &m.CreatedAt); err != nil {
				http.Error(w, "database scan error", http.StatusInternalServerError)
				return
			}
			msgs = append(msgs, m)
		}
		if err := rows.Err(); err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, msgs)

	case http.MethodDelete:
		id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		if err != nil || id <= 0 {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		res, err := db.ExecContext(r.Context(), "DELETE FROM messages WHERE id=?", id)
		if err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		msgCache.delete(id)
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "deleted": id})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleAdminPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	page, err := staticFiles.ReadFile("static/admin.html")
	if err != nil {
		http.Error(w, "admin page not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(page)
}

func newMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/loader.js", handleMemoryAsset("loader.js"))
	mux.HandleFunc("/widget.js", handleMemoryAsset("widget.js"))

	mux.HandleFunc("/api/messages", handleMessages)
	mux.HandleFunc("/api/send", handleSend)
	mux.HandleFunc("/api/poll", handlePoll)
	mux.HandleFunc("/api/version", handleVersion)
	mux.HandleFunc("/api/announcement", handleAnnouncement)

	mux.HandleFunc("/api/admin/login", handleAdminLogin)
	mux.HandleFunc("/api/admin/announcement", adminAuth(handleAdminAnnouncement))
	mux.HandleFunc("/api/admin/messages", adminAuth(handleAdminMessages))
	mux.HandleFunc("/", handleAdminPage)
	return mux
}

func main() {
	initEnvironment()
	defer db.Close()

	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8765"
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           newMux(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Println("Server running on", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal("Server error:", err)
		}
	}()

	<-ctx.Done()
	log.Println("Shutting down server...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Println("Shutdown error:", err)
	}
}
