// Package store 负责 SQLite 持久化（房间、设置、通知历史、QQ 回调消息）。
//
// 使用 modernc.org/sqlite（纯 Go，无 CGO），数据库为单文件 /data/monitor.db。
package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound 记录不存在
var ErrNotFound = errors.New("记录不存在")

// Store 数据库句柄。SQLite 单写者，这里用一个互斥锁串行化写操作，
// 读操作并发（配合 WAL 模式）。
type Store struct {
	db *sql.DB
	mu sync.Mutex
}

// Open 打开（或创建）数据库并建表
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建数据目录失败: %w", err)
		}
	}

	// _pragma 参数通过 DSN 传入，开启 WAL + busy_timeout，减少并发下的 database is locked
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}
	// 单连接即可满足本应用并发量，且避免 SQLite 写冲突
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(time.Hour)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("连接数据库失败: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("建表失败: %w", err)
	}
	return s, nil
}

// Close 关闭数据库
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS rooms (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			platform      TEXT    NOT NULL,
			room_id       TEXT    NOT NULL,
			alias         TEXT    NOT NULL DEFAULT '',
			anchor        TEXT    NOT NULL DEFAULT '',
			title         TEXT    NOT NULL DEFAULT '',
			enabled       INTEGER NOT NULL DEFAULT 1,
			state         TEXT    NOT NULL DEFAULT 'unknown',
			live_label    TEXT    NOT NULL DEFAULT '',
			live_time     TEXT    NOT NULL DEFAULT '',
			online        TEXT    NOT NULL DEFAULT '',
			live_since    TEXT    NOT NULL DEFAULT '',
			last_error    TEXT    NOT NULL DEFAULT '',
			last_checked  TEXT    NOT NULL DEFAULT '',
			changed_at    TEXT    NOT NULL DEFAULT '',
			pending_state TEXT    NOT NULL DEFAULT '',
			pending_count INTEGER NOT NULL DEFAULT 0,
			created_at    TEXT    NOT NULL DEFAULT '',
			UNIQUE(platform, room_id)
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			id         INTEGER PRIMARY KEY CHECK (id = 1),
			data       TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS events (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			room_id    INTEGER NOT NULL DEFAULT 0,
			room_name  TEXT    NOT NULL DEFAULT '',
			platform   TEXT    NOT NULL DEFAULT '',
			type       TEXT    NOT NULL,
			channel    TEXT    NOT NULL,
			target     TEXT    NOT NULL DEFAULT '',
			success    INTEGER NOT NULL,
			error      TEXT    NOT NULL DEFAULT '',
			content    TEXT    NOT NULL DEFAULT '',
			response   TEXT    NOT NULL DEFAULT '',
			attempts   INTEGER NOT NULL DEFAULT 1,
			created_at TEXT    NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_events_created ON events(created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS meta (
			k TEXT PRIMARY KEY,
			v TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS user_messages (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			openid      TEXT NOT NULL,
			type        TEXT NOT NULL,
			nickname    TEXT NOT NULL DEFAULT '',
			last_text   TEXT NOT NULL DEFAULT '',
			received_at TEXT NOT NULL,
			UNIQUE(openid, type)
		)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// ---------------- 房间 ----------------

const roomCols = `id, platform, room_id, alias, anchor, title, enabled, state, live_label,
	live_time, online, live_since, last_error, last_checked, changed_at,
	pending_state, pending_count, created_at`

func scanRoom(sc interface{ Scan(...any) error }) (*Room, error) {
	var r Room
	var enabled int
	err := sc.Scan(&r.ID, &r.Platform, &r.RoomID, &r.Alias, &r.Anchor, &r.Title,
		&enabled, &r.State, &r.LiveLabel, &r.LiveTime, &r.Online, &r.LiveSince,
		&r.LastError, &r.LastChecked, &r.ChangedAt, &r.PendingState, &r.PendingCount,
		&r.CreatedAt)
	if err != nil {
		return nil, err
	}
	r.Enabled = enabled == 1
	return &r, nil
}

// ListRooms 返回全部房间，按 id 升序
func (s *Store) ListRooms() ([]*Room, error) {
	rows, err := s.db.Query(`SELECT ` + roomCols + ` FROM rooms ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Room
	for rows.Next() {
		r, err := scanRoom(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRoom 按 id 查询
func (s *Store) GetRoom(id int64) (*Room, error) {
	row := s.db.QueryRow(`SELECT `+roomCols+` FROM rooms WHERE id = ?`, id)
	r, err := scanRoom(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// CreateRoom 新增房间。平台+房间号唯一。
func (s *Store) CreateRoom(r *Room) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := NowRFC3339()
	r.CreatedAt = now
	res, err := s.db.Exec(`INSERT INTO rooms
		(platform, room_id, alias, anchor, title, enabled, state, live_label, live_time,
		 online, live_since, last_error, last_checked, changed_at, pending_state, pending_count, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.Platform, r.RoomID, r.Alias, r.Anchor, r.Title, boolToInt(r.Enabled), r.State,
		r.LiveLabel, r.LiveTime, r.Online, r.LiveSince, r.LastError, r.LastChecked,
		r.ChangedAt, r.PendingState, r.PendingCount, r.CreatedAt)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("该平台下已存在房间 %s", r.RoomID)
		}
		return err
	}
	r.ID, _ = res.LastInsertId()
	return nil
}

// UpdateRoom 更新房间用户可编辑字段 + 探测结果字段
func (s *Store) UpdateRoom(r *Room) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE rooms SET
		alias=?, anchor=?, title=?, enabled=?, state=?, live_label=?, live_time=?,
		online=?, live_since=?, last_error=?, last_checked=?, changed_at=?,
		pending_state=?, pending_count=? WHERE id=?`,
		r.Alias, r.Anchor, r.Title, boolToInt(r.Enabled), r.State, r.LiveLabel, r.LiveTime,
		r.Online, r.LiveSince, r.LastError, r.LastChecked, r.ChangedAt,
		r.PendingState, r.PendingCount, r.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteRoom 删除房间
func (s *Store) DeleteRoom(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM rooms WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------------- 设置 ----------------

// DefaultSettings 默认设置
func DefaultSettings() *Settings {
	return &Settings{
		PollInterval:    60,
		QQTargets:       []QQTarget{},
		NotifyOnOffline: true,
	}
}

// GetSettings 读取设置；不存在时返回默认值
func (s *Store) GetSettings() (*Settings, error) {
	var data, updated string
	err := s.db.QueryRow(`SELECT data, updated_at FROM settings WHERE id = 1`).Scan(&data, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultSettings(), nil
	}
	if err != nil {
		return nil, err
	}
	st := DefaultSettings()
	if err := json.Unmarshal([]byte(data), st); err != nil {
		// 配置损坏时退回默认值而不是让整个服务挂掉
		return DefaultSettings(), nil
	}
	st.UpdatedAt = updated
	if st.PollInterval == 0 {
		st.PollInterval = 60
	}
	if st.QQTargets == nil {
		st.QQTargets = []QQTarget{}
	}
	return st, nil
}

// SaveSettings 保存设置
func (s *Store) SaveSettings(st *Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st.UpdatedAt = NowRFC3339()
	// UpdatedAt 不写进 JSON 数据里，避免重复
	clone := *st
	clone.UpdatedAt = ""
	b, err := json.Marshal(&clone)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO settings (id, data, updated_at) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET data=excluded.data, updated_at=excluded.updated_at`,
		string(b), st.UpdatedAt)
	return err
}

// ---------------- 通知历史 ----------------

// AddEvent 写入一条通知记录
func (s *Store) AddEvent(e *Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.CreatedAt == "" {
		e.CreatedAt = NowRFC3339()
	}
	res, err := s.db.Exec(`INSERT INTO events
		(room_id, room_name, platform, type, channel, target, success, error, content, response, attempts, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.RoomID, e.RoomName, e.Platform, e.Type, e.Channel, e.Target,
		boolToInt(e.Success), e.Error, e.Content, e.Response, e.Attempts, e.CreatedAt)
	if err != nil {
		return err
	}
	e.ID, _ = res.LastInsertId()
	return nil
}

// ListEvents 最近 N 条通知记录
func (s *Store) ListEvents(limit int) ([]*Event, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT id, room_id, room_name, platform, type, channel, target,
		success, error, content, response, attempts, created_at
		FROM events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Event{}
	for rows.Next() {
		var e Event
		var success int
		if err := rows.Scan(&e.ID, &e.RoomID, &e.RoomName, &e.Platform, &e.Type, &e.Channel,
			&e.Target, &success, &e.Error, &e.Content, &e.Response, &e.Attempts, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Success = success == 1
		out = append(out, &e)
	}
	return out, rows.Err()
}

// CountTodayNotices 今日通知数（按本地日期，只统计成功发送的开播/下播通知）。
//
// created_at 是带本地时区偏移的 RFC3339 字符串（如 2026-11-26T17:29:01+08:00），
// 这里按「本地日期前缀」比较而不是全串比较：即便容器时区变更导致偏移不同，
// 也不会把一个完整的时间戳字符串比较错位。
func (s *Store) CountTodayNotices() (int, error) {
	today := time.Now().Format("2006-01-02")
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM events
		 WHERE success = 1 AND type IN ('live','offline')
		   AND substr(created_at, 1, 10) = ?`, today).Scan(&n)
	return n, err
}

// ---------------- QQ 回调消息（用于提取 openid） ----------------

// UpsertUserMessage 记录/更新一条用户消息（同一 openid 只保留最新）
func (s *Store) UpsertUserMessage(m *UserMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ReceivedAt == "" {
		m.ReceivedAt = NowRFC3339()
	}
	_, err := s.db.Exec(`INSERT INTO user_messages (openid, type, nickname, last_text, received_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(openid, type) DO UPDATE SET
			nickname=excluded.nickname, last_text=excluded.last_text, received_at=excluded.received_at`,
		m.OpenID, m.Type, m.Nickname, m.LastText, m.ReceivedAt)
	return err
}

// ListUserMessages 最近的回调消息
func (s *Store) ListUserMessages(limit int) ([]*UserMessage, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT id, openid, type, nickname, last_text, received_at
		FROM user_messages ORDER BY received_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*UserMessage{}
	for rows.Next() {
		var m UserMessage
		if err := rows.Scan(&m.ID, &m.OpenID, &m.Type, &m.Nickname, &m.LastText, &m.ReceivedAt); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// ---------------- meta（会话密钥等） ----------------

// GetMeta 读取元数据，不存在返回空串
func (s *Store) GetMeta(k string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT v FROM meta WHERE k = ?`, k).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetMeta 写入元数据
func (s *Store) SetMeta(k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO meta (k, v) VALUES (?, ?)
		ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v)
	return err
}

// GetOrCreateSecret 获取（或首次生成）持久化随机密钥，用于签名登录 Cookie。
// 持久化到数据库，保证服务重启后 30 天 Cookie 依然有效。
func (s *Store) GetOrCreateSecret() ([]byte, error) {
	const key = "session_secret"
	v, err := s.GetMeta(key)
	if err != nil {
		return nil, err
	}
	if v != "" {
		return []byte(v), nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	secret := hex.EncodeToString(buf)
	if err := s.SetMeta(key, secret); err != nil {
		return nil, err
	}
	return []byte(secret), nil
}
