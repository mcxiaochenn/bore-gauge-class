package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxEvents    = 200 // 每个房间的课堂动态最多保留多少条
	boardEvents  = 40  // 看板一次返回多少条
	onlineWindow = 120 * time.Second
	fileVersion  = 5
	// readTargetVersion 是引入 read_target 的版本；之后升级 data.json 不能重置老师已经设置的题量。
	readTargetVersion = 4

	// defaultReadTarget 是每轮读数练习的默认题量；老师可以改成 0（不限）或 5/10/15/20。
	defaultReadTarget = 5
	// readTargetMax 是老师可配置的题量上限，防止填出荒唐数字。
	readTargetMax = 100

	// flushInterval 是异步落盘的合并窗口：窗口内的所有改动合并成一次全量写入。
	flushInterval = 500 * time.Millisecond
)

// 角色：owner（超级管理员）> admin（管普通老师）> user（普通老师）。
const (
	RoleOwner = "owner"
	RoleAdmin = "admin"
	RoleUser  = "user"
)

func roleRank(r string) int {
	switch r {
	case RoleOwner:
		return 3
	case RoleAdmin:
		return 2
	case RoleUser:
		return 1
	}
	return 0
}

var (
	reasonKeys = []string{"dir", "nodial", "onlydev", "nosmall", "nobig", "scale", "generic"}

	reasonLabels = map[string]string{
		"dir":     "方向判反",
		"nodial":  "没读指针偏移",
		"onlydev": "把偏差当尺寸",
		"nosmall": "漏读小指针整圈",
		"nobig":   "漏读大指针小数",
		"scale":   "数量级读错",
		"generic": "其他读数偏差",
	}

	moduleLabels = map[string]string{
		"pre":    "课前预习",
		"video":  "课中视频",
		"struct": "结构认知",
		"zero":   "模拟调零",
		"read":   "读数练习",
	}
)

var (
	// ErrUnknownSID 表示签到记录不存在，通常是老师刚清空过本堂课数据。
	ErrUnknownSID = errors.New("unknown sid")
	// ErrUnknownTeacher 表示学生入口里的老师账号不存在或已被删除。
	ErrUnknownTeacher = errors.New("unknown teacher")
	// ErrUserExists 用户名已被占用。
	ErrUserExists = errors.New("user exists")
	// ErrUserNotFound 要操作的用户不存在。
	ErrUserNotFound = errors.New("user not found")
	// ErrCannotDeleteOwner owner 账号不允许删除（包括想删自己的 owner）。
	ErrCannotDeleteOwner = errors.New("cannot delete owner")
	// ErrBadReadTarget 题量配置越界（只允许 0 到 readTargetMax）。
	ErrBadReadTarget = errors.New("bad read target")
	// errStoreClosed 在 Store 已经 Close 之后再要求落盘。
	errStoreClosed = errors.New("store closed")
)

const totalModules = 5

type Progress struct {
	Pre    bool `json:"pre"`
	Video  bool `json:"video"`
	Struct bool `json:"struct"`
	Zero   bool `json:"zero"`
	Read   bool `json:"read"`
}

func (p Progress) Count() int {
	n := 0
	for _, v := range []bool{p.Pre, p.Video, p.Struct, p.Zero, p.Read} {
		if v {
			n++
		}
	}
	return n
}

type ReadStats struct {
	Total int `json:"total"`
	Right int `json:"right"`
	Best  int `json:"best"`
}

type Student struct {
	SID        string         `json:"sid"`
	No         string         `json:"no,omitempty"`
	Name       string         `json:"name"`
	Class      string         `json:"cls"`
	LoginAt    int64          `json:"login_at"`
	LastActive int64          `json:"last_active"`
	Progress   Progress       `json:"progress"`
	PreAnswer  string         `json:"pre_answer,omitempty"`
	Read       ReadStats      `json:"read"`
	Reasons    map[string]int `json:"reasons"`
	EID        string         `json:"eid,omitempty"`
	Evaluation *StudentEval   `json:"evaluation,omitempty"`
}

type Event struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
	TS   int64  `json:"ts"`
}

// User 是老师账号。owner / admin 同时也是老师，有自己的房间。
type User struct {
	Username      string `json:"username"`
	Pass          string `json:"pass"` // pbkdf2-sha256$iter$salt$hash
	Role          string `json:"role"` // owner / admin / user
	CreatedAt     int64  `json:"created_at"`
	PassChangedAt int64  `json:"pass_changed_at"`
	DefaultPass   bool   `json:"default_pass"`
}

// UserView 是返回给前端的用户信息，永远不带口令哈希。
type UserView struct {
	Username    string `json:"username"`
	Role        string `json:"role"`
	CreatedAt   int64  `json:"created_at"`
	DefaultPass bool   `json:"default_pass"`
}

// Room 是一个老师自己的课堂：学生记录 + 动态流 + 本堂课的读数题量配置。
type Room struct {
	Students map[string]*Student `json:"students"`
	Events   []Event             `json:"events"`
	// ReadTarget 是读数练习每轮的题数，0 表示不限题数自由练习。
	ReadTarget int `json:"read_target"`
}

// newRoom 建一个带默认题量的空房间。
func newRoom() *Room {
	return &Room{Students: map[string]*Student{}, ReadTarget: defaultReadTarget}
}

type fileData struct {
	Version int              `json:"version"`
	Users   map[string]*User `json:"users"`
	Rooms   map[string]*Room `json:"rooms"`
}

// fileV2 是上一版的落盘结构（只有管理员/普通老师两档），只用于读取和升级。
type fileV2 struct {
	Version int                `json:"version"`
	Users   map[string]*userV2 `json:"users"`
	Rooms   map[string]*Room   `json:"rooms"`
}

type userV2 struct {
	Username      string `json:"username"`
	Pass          string `json:"pass"`
	IsAdmin       bool   `json:"is_admin"`
	CreatedAt     int64  `json:"created_at"`
	PassChangedAt int64  `json:"pass_changed_at"`
	DefaultPass   bool   `json:"default_pass"`
}

// Store 是全部持久状态：账号表 + 每个老师的房间，落盘到单个 JSON 文件。
//
// 写入策略：业务请求只在锁内改内存并置 dirty，真正的「序列化 + 写 .tmp + rename」
// 交给一个后台协程按 flushInterval 合并执行。这样几十个学生同时登录 / 上报时，
// 锁里不再有全量 JSON 序列化和磁盘 I/O，锁持有时间只剩内存操作。
type Store struct {
	mu    sync.Mutex
	path  string
	users map[string]*User
	rooms map[string]*Room

	dirty    bool            // 有未落盘的改动
	stopped  bool            // Close 之后拒绝再排队落盘
	flushReq chan chan error // 请求后台协程立刻落盘，结果回传
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// NewStore 读取数据文件。文件不存在视为全新部署；
// 文件损坏则直接报错，而不是静默清空——那样会连同旧数据一起丢掉。
func NewStore(path string) (*Store, error) {
	s := &Store{
		path:     path,
		users:    map[string]*User{},
		rooms:    map[string]*Room{},
		flushReq: make(chan chan error),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}

	buf, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := s.load(buf); err != nil {
			return nil, err
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, err
	}
	s.normalize()
	go s.flushLoop()
	return s, nil
}

// load 兼容 v1（扁平的 sid -> 学生）、v2（两档角色）、v3（三级角色）、v4（带题量配置）和 v5（带评价）。
func (s *Store) load(buf []byte) error {
	var head struct {
		Version int `json:"version"`
	}
	_ = json.Unmarshal(buf, &head)

	switch {
	case head.Version >= 3:
		var f fileData
		if err := json.Unmarshal(buf, &f); err != nil {
			return fmt.Errorf("%s 解析失败：%v\n请修复该文件，或先把它改名备份再用空文件启动", s.path, err)
		}
		s.users = f.Users
		s.rooms = f.Rooms
		s.applyReadTargetDefaults(head.Version)
		return nil

	case head.Version == 2:
		var f fileV2
		if err := json.Unmarshal(buf, &f); err != nil {
			return fmt.Errorf("%s 解析失败：%v\n请修复该文件，或先把它改名备份再用空文件启动", s.path, err)
		}
		s.users = map[string]*User{}
		for name, u := range f.Users {
			role := RoleUser
			if u.IsAdmin {
				role = RoleOwner // 两档时代的管理员就是现在的 owner
			}
			s.users[name] = &User{
				Username:      u.Username,
				Pass:          u.Pass,
				Role:          role,
				CreatedAt:     u.CreatedAt,
				PassChangedAt: u.PassChangedAt,
				DefaultPass:   u.DefaultPass,
			}
		}
		s.rooms = f.Rooms
		s.applyReadTargetDefaults(head.Version)
		return nil
	}

	// v1：整份文件就是一张学生表，没有账号概念，全部归到 admin 名下。
	var legacy map[string]*Student
	if err := json.Unmarshal(buf, &legacy); err != nil {
		return fmt.Errorf("%s 解析失败：%v\n请修复该文件，或先把它改名备份再用空文件启动", s.path, err)
	}
	if len(legacy) > 0 {
		r := newRoom()
		r.Students = legacy
		s.rooms[defaultAdminUser] = r
	}
	return nil
}

// applyReadTargetDefaults 给旧版本数据文件补默认题量。
// 老文件里根本没有 read_target 字段，解析出来是 0，不能直接当成「不限题数」。
func (s *Store) applyReadTargetDefaults(fromVersion int) {
	if fromVersion >= readTargetVersion {
		return
	}
	for _, r := range s.rooms {
		if r != nil {
			r.ReadTarget = defaultReadTarget
		}
	}
}

func (s *Store) normalize() {
	if s.users == nil {
		s.users = map[string]*User{}
	}
	if s.rooms == nil {
		s.rooms = map[string]*Room{}
	}
	for name, u := range s.users {
		u.Username = name
		if roleRank(u.Role) == 0 {
			u.Role = RoleUser
		}
	}
	for _, r := range s.rooms {
		if r.Students == nil {
			r.Students = map[string]*Student{}
		}
		if r.ReadTarget < 0 || r.ReadTarget > readTargetMax {
			r.ReadTarget = defaultReadTarget
		}
		seenEID := make(map[string]bool, len(r.Students))
		changedEID := false
		for sid, st := range r.Students {
			st.SID = sid
			if st.Reasons == nil {
				st.Reasons = map[string]int{}
			}
			for _, k := range reasonKeys {
				if _, ok := st.Reasons[k]; !ok {
					st.Reasons[k] = 0
				}
			}
			if st.EID != "" && !seenEID[st.EID] {
				seenEID[st.EID] = true
			} else {
				for {
					eid := randToken(8)
					if !seenEID[eid] {
						st.EID = eid
						seenEID[eid] = true
						changedEID = true
						break
					}
				}
			}
		}
		if changedEID {
			s.dirty = true
		}
		if len(r.Events) > maxEvents {
			r.Events = r.Events[:maxEvents]
		}
	}
}

func (s *Store) Path() string { return s.path }

/* ---------------------------------------------------------------- 持久化 */

// markDirtyLocked 标记「内存比磁盘新」，由后台协程在下一个窗口统一落盘。
func (s *Store) markDirtyLocked() { s.dirty = true }

// flushLoop 是唯一的写盘者：定时合并刷新 + 响应显式 Flush + 退出前收尾。
// 所有写入都排在这一个协程里，天然串行，不会出现旧快照覆盖新快照。
func (s *Store) flushLoop() {
	defer close(s.doneCh)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			if err := s.flushOnce(); err != nil {
				log.Printf("退出前落盘失败: %v", err)
			}
			return
		case req := <-s.flushReq:
			req <- s.flushOnce()
		case <-ticker.C:
			if err := s.flushOnce(); err != nil {
				log.Printf("落盘失败（下个窗口重试）: %v", err)
			}
		}
	}
}

// flushOnce 锁内取深拷贝快照并清 dirty，锁外序列化和写盘。
func (s *Store) flushOnce() error {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	snap := s.snapshotLocked()
	s.dirty = false
	s.mu.Unlock()

	if err := writeDataFile(s.path, snap); err != nil {
		// 写失败要保住 dirty，否则内存里的改动会被下一次干净启动悄悄抹掉。
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return err
	}
	return nil
}

// snapshotLocked 深拷贝当前状态。拷贝本身是纯内存操作，比序列化便宜得多，
// 之后所有 JSON 编码和磁盘 I/O 都在锁外做。
func (s *Store) snapshotLocked() fileData {
	f := fileData{
		Version: fileVersion,
		Users:   make(map[string]*User, len(s.users)),
		Rooms:   make(map[string]*Room, len(s.rooms)),
	}
	for name, u := range s.users {
		cp := *u
		f.Users[name] = &cp
	}
	for name, r := range s.rooms {
		rc := &Room{
			Students:   make(map[string]*Student, len(r.Students)),
			Events:     append([]Event(nil), r.Events...),
			ReadTarget: r.ReadTarget,
		}
		for sid, st := range r.Students {
			sc := *st
			sc.Reasons = make(map[string]int, len(st.Reasons))
			for k, v := range st.Reasons {
				sc.Reasons[k] = v
			}
			sc.Evaluation = cloneStudentEval(st.Evaluation)
			rc.Students[sid] = &sc
		}
		f.Rooms[name] = rc
	}
	return f
}

// Flush 立刻把当前状态落盘并等结果。管理类低频操作和进程退出用它。
func (s *Store) Flush() error {
	s.mu.Lock()
	stopped := s.stopped
	s.mu.Unlock()
	if stopped {
		return errStoreClosed
	}
	req := make(chan error, 1)
	select {
	case s.flushReq <- req:
	case <-s.stopCh:
		return errStoreClosed
	}
	select {
	case err := <-req:
		return err
	case <-s.stopCh:
		return errStoreClosed
	}
}

// Close 停掉后台协程并做最后一次落盘，重复调用安全。
func (s *Store) Close() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	s.mu.Unlock()

	close(s.stopCh)
	<-s.doneCh
}

// writeDataFile 原子写：先写 .tmp 再 rename，覆盖前留一份 .bak。
func writeDataFile(path string, f fileData) error {
	buf, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil {
		_ = os.WriteFile(path+".bak", old, 0o644)
	}
	return os.Rename(tmp, path)
}

/* ---------------------------------------------------------------- 账号 */

// SeedAdmin 只在完全没有任何账号时创建初始 owner，返回是否创建。
// 账号类操作频率极低，仍然同步落盘，调用方拿到的返回值就是磁盘的真实结果。
func (s *Store) SeedAdmin(name, encoded string) (bool, error) {
	s.mu.Lock()
	if len(s.users) > 0 {
		s.mu.Unlock()
		return false, nil
	}
	now := nowMS()
	s.users[name] = &User{
		Username:      name,
		Pass:          encoded,
		Role:          RoleOwner,
		CreatedAt:     now,
		PassChangedAt: now,
		DefaultPass:   true,
	}
	if s.rooms[name] == nil {
		s.rooms[name] = newRoom()
	}
	s.markDirtyLocked()
	s.mu.Unlock()

	return true, s.Flush()
}

// User 返回账号副本，调用方拿不到内部指针。
func (s *Store) User(name string) (User, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[name]
	if !ok {
		return User{}, false
	}
	return *u, true
}

func (s *Store) ListUsers() []UserView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]UserView, 0, len(s.users))
	for _, u := range s.users {
		out = append(out, UserView{
			Username:    u.Username,
			Role:        u.Role,
			CreatedAt:   u.CreatedAt,
			DefaultPass: u.DefaultPass,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

func (s *Store) CreateUser(name, encoded, role string) error {
	s.mu.Lock()
	if _, ok := s.users[name]; ok {
		s.mu.Unlock()
		return ErrUserExists
	}
	now := nowMS()
	s.users[name] = &User{
		Username:      name,
		Pass:          encoded,
		Role:          role,
		CreatedAt:     now,
		PassChangedAt: now,
		DefaultPass:   false,
	}
	if s.rooms[name] == nil {
		s.rooms[name] = newRoom()
	}
	s.markDirtyLocked()
	s.mu.Unlock()

	return s.Flush()
}

// DeleteUser 删账号连同他的房间。
// 能不能删（删自己、删 owner、admin 只能删 user）由 handler 按调用者角色判断。
func (s *Store) DeleteUser(name string) error {
	s.mu.Lock()
	u, ok := s.users[name]
	if !ok {
		s.mu.Unlock()
		return ErrUserNotFound
	}
	if u.Role == RoleOwner {
		s.mu.Unlock()
		return ErrCannotDeleteOwner
	}
	delete(s.users, name)
	delete(s.rooms, name)
	s.markDirtyLocked()
	s.mu.Unlock()

	return s.Flush()
}

func (s *Store) SetPassword(name, encoded string, isDefault bool) error {
	s.mu.Lock()
	u, ok := s.users[name]
	if !ok {
		s.mu.Unlock()
		return ErrUserNotFound
	}
	u.Pass = encoded
	u.PassChangedAt = nowMS()
	u.DefaultPass = isDefault
	s.markDirtyLocked()
	s.mu.Unlock()

	return s.Flush()
}

/* ---------------------------------------------------------------- 房间 */

func (s *Store) roomLocked(name string) *Room {
	return s.rooms[name]
}

func (s *Store) roomOrCreateLocked(name string) *Room {
	r := s.rooms[name]
	if r == nil {
		r = newRoom()
		s.rooms[name] = r
	}
	return r
}

// ReadTarget 返回这个房间配置的每轮读数题量（0 表示不限）。
func (s *Store) ReadTarget(room string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rooms[room]
	if r == nil {
		return defaultReadTarget
	}
	return r.ReadTarget
}

// SetReadTarget 保存老师设置的本堂课读数题量，0 表示不限。老师点一次，同步落盘。
func (s *Store) SetReadTarget(room string, n int) error {
	if n < 0 || n > readTargetMax {
		return ErrBadReadTarget
	}
	s.mu.Lock()
	if _, ok := s.users[room]; !ok {
		s.mu.Unlock()
		return ErrUnknownTeacher
	}
	r := s.roomOrCreateLocked(room)
	changed := r.ReadTarget != n
	r.ReadTarget = n
	if changed {
		s.markDirtyLocked()
	}
	s.mu.Unlock()

	if !changed {
		return nil
	}
	return s.Flush()
}

func (s *Store) pushLocked(r *Room, e Event) {
	r.Events = append([]Event{e}, r.Events...)
	if len(r.Events) > maxEvents {
		r.Events = r.Events[:maxEvents]
	}
}

// Login 按「班级+学号」优先、其次「班级+姓名」复用已有记录，
// 这样同一学生换手机重新签到不会变成两个人，同班重名的学生填了学号也不会被合并。
//
// 只改内存并置 dirty，落盘交给后台合并刷新：几十人同时扫码时不再排队等磁盘。
func (s *Store) Login(room, class, no, name string) (sid string, isNew bool, err error) {
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.users[room]; !ok {
		return "", false, ErrUnknownTeacher
	}
	r := s.roomOrCreateLocked(room)

	for k, st := range r.Students {
		if st.Class != class {
			continue
		}
		if no != "" {
			if st.No == no {
				st.Name = name
				st.LastActive = now
				s.markDirtyLocked()
				return k, false, nil
			}
			continue
		}
		if st.No == "" && st.Name == name {
			st.LastActive = now
			s.markDirtyLocked()
			return k, false, nil
		}
	}

	sid = s.newSIDLocked(r)
	st := &Student{
		SID:        sid,
		No:         no,
		Name:       name,
		Class:      class,
		LoginAt:    now,
		LastActive: now,
		Reasons:    map[string]int{},
		EID:        s.newEvalIDLocked(r),
	}
	for _, k := range reasonKeys {
		st.Reasons[k] = 0
	}
	r.Students[sid] = st

	who := name
	if no != "" {
		who = no + " " + name
	}
	s.pushLocked(r, Event{Kind: "join", Text: fmt.Sprintf("%s %s 扫码签到", class, who), TS: now})
	s.markDirtyLocked()
	return sid, true, nil
}

func (s *Store) newSIDLocked(r *Room) string {
	for {
		sid := randToken(6)
		if _, exists := r.Students[sid]; !exists {
			return sid
		}
	}
}

// newEvalIDLocked 给评价接口生成一个公开的学生定位符，和登录用的 SID 分开，避免把 sid 暴露给同班同学。
func (s *Store) newEvalIDLocked(r *Room) string {
	for {
		eid := randToken(8)
		used := false
		for _, st := range r.Students {
			if st.EID == eid {
				used = true
				break
			}
		}
		if !used {
			return eid
		}
	}
}

// Report 合并一次学生上报。进度只进不退，成绩与错因取最大值：
// 学生换手机后本地计数从零开始，也不会把服务器上的成绩冲掉。
//
// 和 Login 一样只在锁内改内存，落盘走后台合并刷新。
func (s *Store) Report(room, sid string, p *Progress, rd *ReadStats, reasons map[string]int, preAnswer string) ([]Event, error) {
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.users[room]; !ok {
		return nil, ErrUnknownTeacher
	}
	r := s.roomOrCreateLocked(room)
	st, ok := r.Students[sid]
	if !ok {
		return nil, ErrUnknownSID
	}

	var events []Event
	if p != nil {
		if p.Pre && !st.Progress.Pre {
			st.Progress.Pre = true
			events = append(events, Event{Kind: "module", TS: now,
				Text: fmt.Sprintf("%s 完成「%s」", st.Name, moduleLabels["pre"])})
		}
		if p.Video && !st.Progress.Video {
			st.Progress.Video = true
			events = append(events, Event{Kind: "module", TS: now,
				Text: fmt.Sprintf("%s 完成「%s」", st.Name, moduleLabels["video"])})
		}
		if p.Struct && !st.Progress.Struct {
			st.Progress.Struct = true
			events = append(events, Event{Kind: "module", TS: now,
				Text: fmt.Sprintf("%s 完成「%s」", st.Name, moduleLabels["struct"])})
		}
		if p.Zero && !st.Progress.Zero {
			st.Progress.Zero = true
			events = append(events, Event{Kind: "module", TS: now,
				Text: fmt.Sprintf("%s 完成「%s」", st.Name, moduleLabels["zero"])})
		}
		if p.Read && !st.Progress.Read {
			st.Progress.Read = true
			events = append(events, Event{Kind: "module", TS: now,
				Text: fmt.Sprintf("%s 完成「%s」", st.Name, moduleLabels["read"])})
		}
	}
	if preAnswer != "" {
		st.PreAnswer = preAnswer
	}

	if rd != nil {
		before := st.Read.Total
		st.Read.Total = max(st.Read.Total, rd.Total)
		st.Read.Right = max(st.Read.Right, rd.Right)
		st.Read.Best = max(st.Read.Best, rd.Best)
		if st.Read.Total > before {
			rate := 0
			if st.Read.Total > 0 {
				rate = st.Read.Right * 100 / st.Read.Total
			}
			events = append(events, Event{Kind: "read", TS: now,
				Text: fmt.Sprintf("%s 读数练习累计 %d 题，正确率 %d%%", st.Name, st.Read.Total, rate)})
		}
	}

	for k, v := range reasons {
		if _, known := st.Reasons[k]; known && v > st.Reasons[k] {
			st.Reasons[k] = v
		}
	}

	st.LastActive = now
	for _, e := range events {
		s.pushLocked(r, e)
	}
	s.markDirtyLocked()
	return events, nil
}

// Reset 清空某个房间的全部数据，不影响别的老师。保留本堂课的题量配置。
func (s *Store) Reset(room string) error {
	s.mu.Lock()
	if _, ok := s.users[room]; !ok {
		s.mu.Unlock()
		return ErrUnknownTeacher
	}
	r := s.roomOrCreateLocked(room)
	r.Students = map[string]*Student{}
	r.Events = nil
	s.markDirtyLocked()
	s.mu.Unlock()

	return s.Flush()
}

/* ---------------------------------------------------------------- 评价 */

// EvalState 返回某个学生评价页需要的全部数据；同班互评名单只带公开的 EID，不带对方的 SID。
func (s *Store) EvalState(room, sid string) (StudentEvalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out StudentEvalState
	if _, ok := s.users[room]; !ok {
		return out, ErrUnknownTeacher
	}
	r := s.roomLocked(room)
	if r == nil {
		return out, ErrUnknownSID
	}
	me := r.Students[sid]
	if me == nil {
		return out, ErrUnknownSID
	}
	out.Me = EvalMe{Name: me.Name, Class: me.Class, No: me.No, EID: me.EID}
	if me.Evaluation != nil {
		if evalSheetValid(me.Evaluation.Self) {
			out.SelfScores = append([]int(nil), me.Evaluation.Self.Scores...)
		}
		out.TeacherDone = evalSheetValid(me.Evaluation.Teacher)
	}
	out.Result = buildEvalView(me.Evaluation)
	out.ReceivedPeerCount = out.Result.PeerCount
	out.Peers = make([]EvalPeerView, 0)
	for _, st := range r.Students {
		if st.SID == sid || st.Class != me.Class {
			continue
		}
		p := EvalPeerView{EID: st.EID, Name: st.Name, Class: st.Class, No: st.No}
		// 我给这位同学的评分存在对方的 Peers[sid] 里（key 是评价人）；不是我自己收到的 Peers。
		if st.Evaluation != nil {
			if sheet := st.Evaluation.Peers[sid]; evalSheetValid(sheet) {
				p.MyScores = append([]int(nil), sheet.Scores...)
			}
		}
		out.Peers = append(out.Peers, p)
	}
	sortEvalPeers(out.Peers)
	return out, nil
}

// SetSelfEval 写入/覆盖学生给自己的五项原始分。
func (s *Store) SetSelfEval(room, sid string, scores []int) error {
	if err := validateEvalScores(scores); err != nil {
		return err
	}
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.users[room]; !ok {
		return ErrUnknownTeacher
	}
	r := s.roomLocked(room)
	if r == nil || r.Students[sid] == nil {
		return ErrUnknownSID
	}
	st := r.Students[sid]
	if st.Evaluation == nil {
		st.Evaluation = &StudentEval{}
	}
	st.Evaluation.Self = &EvalSheet{Scores: append([]int(nil), scores...), At: now}
	s.markDirtyLocked()
	return nil
}

// SetPeerEval 写入/覆盖评价人 sid 对同班目标学生 targetEID 的互评；每个评价人对同一目标只留一份。
func (s *Store) SetPeerEval(room, sid, targetEID string, scores []int) error {
	if err := validateEvalScores(scores); err != nil {
		return err
	}
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.users[room]; !ok {
		return ErrUnknownTeacher
	}
	r := s.roomLocked(room)
	if r == nil || r.Students[sid] == nil {
		return ErrUnknownSID
	}
	evaluator := r.Students[sid]
	var target *Student
	for _, st := range r.Students {
		if st.EID == targetEID {
			target = st
			break
		}
	}
	if target == nil {
		return ErrUnknownEvalTarget
	}
	if target.SID == sid {
		return ErrBadEvalTarget
	}
	if target.Class != evaluator.Class {
		return ErrBadEvalTarget
	}
	if target.Evaluation == nil {
		target.Evaluation = &StudentEval{}
	}
	if target.Evaluation.Peers == nil {
		target.Evaluation.Peers = make(map[string]*EvalSheet)
	}
	target.Evaluation.Peers[sid] = &EvalSheet{Scores: append([]int(nil), scores...), At: now}
	s.markDirtyLocked()
	return nil
}

// SetTeacherEval 写入/覆盖老师给某个学生的师评；调用前已由 requireUser 校验老师身份。
func (s *Store) SetTeacherEval(room, targetEID string, scores []int) error {
	if err := validateEvalScores(scores); err != nil {
		return err
	}
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.users[room]; !ok {
		return ErrUnknownTeacher
	}
	r := s.roomLocked(room)
	if r == nil {
		return ErrUnknownEvalTarget
	}
	for _, st := range r.Students {
		if st.EID == targetEID {
			if st.Evaluation == nil {
				st.Evaluation = &StudentEval{}
			}
			st.Evaluation.Teacher = &EvalSheet{Scores: append([]int(nil), scores...), At: now}
			s.markDirtyLocked()
			return nil
		}
	}
	return ErrUnknownEvalTarget
}

/* ---------------------------------------------------------------- 聚合 */

type BoardStudent struct {
	SID        string   `json:"sid"`
	No         string   `json:"no,omitempty"`
	Name       string   `json:"name"`
	Class      string   `json:"cls"`
	EID        string   `json:"eid"`
	Evaluation EvalView `json:"evaluation"`
	Progress   Progress `json:"progress"`
	PreAnswer  string   `json:"pre_answer,omitempty"`
	Done       int      `json:"done"`
	Total      int      `json:"total"`
	Right      int      `json:"right"`
	Wrong      int      `json:"wrong"`
	Best       int      `json:"best"`
	Rate       int      `json:"rate"`
	Active     bool     `json:"active"`
	LastActive int64    `json:"last_active"`
	LoginAt    int64    `json:"login_at"`
	// Reasons 是这个学生七类错因各自的累计次数，老师可以点开看完整明细。
	Reasons map[string]int `json:"reasons"`
}

type BoardClass struct {
	Class string `json:"cls"`
	Count int    `json:"count"`
	Done3 int    `json:"done3"`
	Total int    `json:"total"`
	Right int    `json:"right"`
	Rate  int    `json:"rate"`
}

type Board struct {
	OK           bool           `json:"ok"`
	Teacher      string         `json:"teacher"`
	Count        int            `json:"count"`
	Online       int            `json:"online"`
	Finished     int            `json:"finished"`
	AvgRate      int            `json:"avg_rate"`
	TotalAnswers int            `json:"total_answers"`
	ReadTarget   int            `json:"read_target"`
	Reasons      map[string]int `json:"reasons"`
	Classes      []BoardClass   `json:"classes"`
	Students     []BoardStudent `json:"students"`
	Events       []Event        `json:"events"`
	TS           int64          `json:"ts"`
}

// Board 汇总某个老师房间的数据。
func (s *Store) Board(room string) Board {
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()

	b := Board{
		OK:         true,
		Teacher:    room,
		ReadTarget: defaultReadTarget,
		Reasons:    map[string]int{},
		Students:   make([]BoardStudent, 0),
		Classes:    make([]BoardClass, 0),
		Events:     make([]Event, 0),
		TS:         now,
	}
	for _, k := range reasonKeys {
		b.Reasons[k] = 0
	}

	r := s.roomLocked(room)
	if r == nil {
		return b
	}
	b.ReadTarget = r.ReadTarget

	classes := map[string]*BoardClass{}
	for sid, st := range r.Students {
		done := st.Progress.Count()
		rate := 0
		if st.Read.Total > 0 {
			rate = st.Read.Right * 100 / st.Read.Total
		}
		active := now-st.LastActive < int64(onlineWindow/time.Millisecond)
		if active {
			b.Online++
		}
		if done == totalModules {
			b.Finished++
		}
		b.TotalAnswers += st.Read.Total

		// 每个学生的七类错因明细：看板上要能直接定位到个人。
		reasons := make(map[string]int, len(reasonKeys))
		wrong := 0
		for _, k := range reasonKeys {
			n := st.Reasons[k]
			reasons[k] = n
			wrong += n
			b.Reasons[k] += n
		}
		// 错题数优先按「答题数 - 答对数」算；错因计数更大时取错因累加，
		// 防止学生只上报错因没上报成绩时看板显示成 0。
		if answeredWrong := st.Read.Total - st.Read.Right; answeredWrong > wrong {
			wrong = answeredWrong
		}

		b.Students = append(b.Students, BoardStudent{
			SID: sid, No: st.No, Name: st.Name, Class: st.Class,
			EID: st.EID, Evaluation: buildEvalView(st.Evaluation),
			Progress: st.Progress, PreAnswer: st.PreAnswer, Done: done,
			Total: st.Read.Total, Right: st.Read.Right, Wrong: wrong, Best: st.Read.Best,
			Rate: rate, Active: active, LastActive: st.LastActive, LoginAt: st.LoginAt,
			Reasons: reasons,
		})

		c := classes[st.Class]
		if c == nil {
			c = &BoardClass{Class: st.Class}
			classes[st.Class] = c
		}
		c.Count++
		if done == totalModules {
			c.Done3++
		}
		c.Total += st.Read.Total
		c.Right += st.Read.Right
	}
	b.Count = len(b.Students)

	totRight := 0
	for _, st := range b.Students {
		totRight += st.Right
	}
	if b.TotalAnswers > 0 {
		b.AvgRate = totRight * 100 / b.TotalAnswers
	}

	sort.Slice(b.Students, func(i, j int) bool { return b.Students[i].LoginAt < b.Students[j].LoginAt })
	for _, c := range classes {
		if c.Total > 0 {
			c.Rate = c.Right * 100 / c.Total
		}
		b.Classes = append(b.Classes, *c)
	}
	sort.Slice(b.Classes, func(i, j int) bool { return b.Classes[i].Count > b.Classes[j].Count })

	n := len(r.Events)
	if n > boardEvents {
		n = boardEvents
	}
	b.Events = append(b.Events, r.Events[:n]...)
	return b
}

// CSV 导出某个老师房间的成绩，带 UTF-8 BOM，Excel 直接打开中文不乱码。
func (s *Store) CSV(room string) []byte {
	s.mu.Lock()
	rows := make([]*Student, 0)
	if r := s.roomLocked(room); r != nil {
		for _, st := range r.Students {
			cp := *st
			cp.Reasons = make(map[string]int, len(st.Reasons))
			for k, v := range st.Reasons {
				cp.Reasons[k] = v
			}
			cp.Evaluation = cloneStudentEval(st.Evaluation)
			rows = append(rows, &cp)
		}
	}
	s.mu.Unlock()

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Class != rows[j].Class {
			return rows[i].Class < rows[j].Class
		}
		return rows[i].LoginAt < rows[j].LoginAt
	})

	var b strings.Builder
	b.WriteString("\ufeff")
	b.WriteString("班级,学号,姓名,签到时间,课前预习,课前简答,课中视频,结构认知,模拟调零,读数练习,答题数,答对数,正确率,最长连对")
	for _, k := range reasonKeys {
		b.WriteString(",")
		b.WriteString(reasonLabels[k])
	}
	b.WriteString(",评价自评,评价互评份数,评价师评,评价实得分_前期准备,评价实得分_零位校对,评价实得分_实操过程,评价实得分_记录判定,评价实得分_7S,评价总分")
	b.WriteString("\n")

	for _, st := range rows {
		rate := ""
		if st.Read.Total > 0 {
			rate = fmt.Sprintf("%d%%", st.Read.Right*100/st.Read.Total)
		}
		b.WriteString(csvCell(st.Class) + ",")
		b.WriteString(csvCell(st.No) + ",")
		b.WriteString(csvCell(st.Name) + ",")
		b.WriteString(csvCell(fmtTS(st.LoginAt)) + ",")
		b.WriteString(csvCell(done(st.Progress.Pre)) + ",")
		b.WriteString(csvCell(st.PreAnswer) + ",")
		b.WriteString(csvCell(done(st.Progress.Video)) + ",")
		b.WriteString(csvCell(done(st.Progress.Struct)) + ",")
		b.WriteString(csvCell(done(st.Progress.Zero)) + ",")
		b.WriteString(csvCell(done(st.Progress.Read)) + ",")
		b.WriteString(fmt.Sprintf("%d,%d,%s,%d", st.Read.Total, st.Read.Right, rate, st.Read.Best))
		for _, k := range reasonKeys {
			b.WriteString(fmt.Sprintf(",%d", st.Reasons[k]))
		}
		ev := buildEvalView(st.Evaluation)
		selfStatus, teacherStatus := "未交", "未交"
		if len(ev.SelfScores) > 0 {
			selfStatus = "已交"
		}
		if len(ev.TeacherScores) > 0 {
			teacherStatus = "已交"
		}
		b.WriteString(fmt.Sprintf(",%s,%d,%s", selfStatus, ev.PeerCount, teacherStatus))
		for i := range evalItems {
			if ev.Ready && i < len(ev.Weighted) {
				b.WriteString(fmt.Sprintf(",%.2f", ev.Weighted[i]))
			} else {
				b.WriteString(",")
			}
		}
		if ev.Ready && ev.Total != nil {
			b.WriteString(fmt.Sprintf(",%.2f", *ev.Total))
		} else {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

func done(v bool) string {
	if v {
		return "已完成"
	}
	return "未完成"
}

// csvCell 负责两件事：处理分隔符，以及中和 Excel 公式注入。
// 以 = + - @ 或制表符开头的值，在 Excel/WPS 里会被当公式执行，
// 前面加一个单引号强制成文本（这也是 OWASP 推荐的写法）。
func csvCell(v string) string {
	if needsFormulaGuard(v) {
		v = "'" + v
	}
	if strings.ContainsAny(v, ",\"\n\r") {
		return `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
	}
	return v
}

func needsFormulaGuard(v string) bool {
	t := strings.TrimLeft(v, " \t\r\n")
	if t == "" {
		return false
	}
	switch t[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return true
	}
	return false
}

func nowMS() int64 { return time.Now().UnixMilli() }

func fmtTS(ms int64) string {
	return time.UnixMilli(ms).Format("2006-01-02 15:04:05")
}
