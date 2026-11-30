package main

import (
	"encoding/json"
	"errors"
	"fmt"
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
	fileVersion  = 3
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
)

type Progress struct {
	Struct bool `json:"struct"`
	Zero   bool `json:"zero"`
	Read   bool `json:"read"`
}

func (p Progress) Count() int {
	n := 0
	for _, v := range []bool{p.Struct, p.Zero, p.Read} {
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
	Read       ReadStats      `json:"read"`
	Reasons    map[string]int `json:"reasons"`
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

// Room 是一个老师自己的课堂：学生记录 + 动态流。
type Room struct {
	Students map[string]*Student `json:"students"`
	Events   []Event             `json:"events"`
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
type Store struct {
	mu    sync.Mutex
	path  string
	users map[string]*User
	rooms map[string]*Room
}

// NewStore 读取数据文件。文件不存在视为全新部署；
// 文件损坏则直接报错，而不是静默清空——那样会连同旧数据一起丢掉。
func NewStore(path string) (*Store, error) {
	s := &Store{
		path:  path,
		users: map[string]*User{},
		rooms: map[string]*Room{},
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
	return s, nil
}

// load 兼容 v1（扁平的 sid -> 学生）、v2（两档角色）和 v3（三级角色）。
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
		return nil
	}

	// v1：整份文件就是一张学生表，没有账号概念，全部归到 admin 名下。
	var legacy map[string]*Student
	if err := json.Unmarshal(buf, &legacy); err != nil {
		return fmt.Errorf("%s 解析失败：%v\n请修复该文件，或先把它改名备份再用空文件启动", s.path, err)
	}
	if len(legacy) > 0 {
		s.rooms[defaultAdminUser] = &Room{Students: legacy}
	}
	return nil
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
		}
		if len(r.Events) > maxEvents {
			r.Events = r.Events[:maxEvents]
		}
	}
}

func (s *Store) Path() string { return s.path }

// saveLocked 原子写：先写 .tmp 再 rename，失败时保留旧文件和 .bak。
func (s *Store) saveLocked() error {
	f := fileData{Version: fileVersion, Users: s.users, Rooms: s.rooms}
	buf, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return err
	}
	if old, err := os.ReadFile(s.path); err == nil {
		_ = os.WriteFile(s.path+".bak", old, 0o644)
	}
	return os.Rename(tmp, s.path)
}

/* ---------------------------------------------------------------- 账号 */

// SeedAdmin 只在完全没有任何账号时创建初始 owner，返回是否创建。
func (s *Store) SeedAdmin(name, encoded string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.users) > 0 {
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
		s.rooms[name] = &Room{Students: map[string]*Student{}}
	}
	return true, s.saveLocked()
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
	defer s.mu.Unlock()
	if _, ok := s.users[name]; ok {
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
		s.rooms[name] = &Room{Students: map[string]*Student{}}
	}
	return s.saveLocked()
}

// DeleteUser 删账号连同他的房间。
// 能不能删（删自己、删 owner、admin 只能删 user）由 handler 按调用者角色判断。
func (s *Store) DeleteUser(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[name]
	if !ok {
		return ErrUserNotFound
	}
	if u.Role == RoleOwner {
		return ErrCannotDeleteOwner
	}
	delete(s.users, name)
	delete(s.rooms, name)
	return s.saveLocked()
}

func (s *Store) SetPassword(name, encoded string, isDefault bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[name]
	if !ok {
		return ErrUserNotFound
	}
	u.Pass = encoded
	u.PassChangedAt = nowMS()
	u.DefaultPass = isDefault
	return s.saveLocked()
}

/* ---------------------------------------------------------------- 房间 */

func (s *Store) roomLocked(name string) *Room {
	return s.rooms[name]
}

func (s *Store) roomOrCreateLocked(name string) *Room {
	r := s.rooms[name]
	if r == nil {
		r = &Room{Students: map[string]*Student{}}
		s.rooms[name] = r
	}
	return r
}

func (s *Store) pushLocked(r *Room, e Event) {
	r.Events = append([]Event{e}, r.Events...)
	if len(r.Events) > maxEvents {
		r.Events = r.Events[:maxEvents]
	}
}

// Login 按「班级+学号」优先、其次「班级+姓名」复用已有记录，
// 这样同一学生换手机重新签到不会变成两个人，同班重名的学生填了学号也不会被合并。
func (s *Store) Login(room, class, no, name string) (sid string, isNew bool, err error) {
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.users[room]; !ok {
		return "", false, ErrUnknownTeacher
	}
	r := s.roomLocked(room)

	for k, st := range r.Students {
		if st.Class != class {
			continue
		}
		if no != "" {
			if st.No == no {
				st.Name = name
				st.LastActive = now
				return k, false, nil
			}
			continue
		}
		if st.No == "" && st.Name == name {
			st.LastActive = now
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
	}
	for _, k := range reasonKeys {
		st.Reasons[k] = 0
	}
	r.Students[sid] = st

	if err := s.saveLocked(); err != nil {
		return sid, true, err
	}
	who := name
	if no != "" {
		who = no + " " + name
	}
	s.pushLocked(r, Event{Kind: "join", Text: fmt.Sprintf("%s %s 扫码签到", class, who), TS: now})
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

// Report 合并一次学生上报。进度只进不退，成绩与错因取最大值：
// 学生换手机后本地计数从零开始，也不会把服务器上的成绩冲掉。
func (s *Store) Report(room, sid string, p *Progress, rd *ReadStats, reasons map[string]int) ([]Event, error) {
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.users[room]; !ok {
		return nil, ErrUnknownTeacher
	}
	r := s.roomLocked(room)
	if r == nil {
		return nil, ErrUnknownSID
	}
	st, ok := r.Students[sid]
	if !ok {
		return nil, ErrUnknownSID
	}

	var events []Event
	if p != nil {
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
	if err := s.saveLocked(); err != nil {
		return events, err
	}
	for _, e := range events {
		s.pushLocked(r, e)
	}
	return events, nil
}

// Reset 清空某个房间的全部数据，不影响别的老师。
func (s *Store) Reset(room string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.users[room]; !ok {
		return ErrUnknownTeacher
	}
	s.rooms[room] = s.roomOrCreateLocked(room)
	s.rooms[room].Students = map[string]*Student{}
	s.rooms[room].Events = nil
	return s.saveLocked()
}

/* ---------------------------------------------------------------- 聚合 */

type BoardStudent struct {
	SID        string   `json:"sid"`
	No         string   `json:"no,omitempty"`
	Name       string   `json:"name"`
	Class      string   `json:"cls"`
	Progress   Progress `json:"progress"`
	Done       int      `json:"done"`
	Total      int      `json:"total"`
	Right      int      `json:"right"`
	Best       int      `json:"best"`
	Rate       int      `json:"rate"`
	Active     bool     `json:"active"`
	LastActive int64    `json:"last_active"`
	LoginAt    int64    `json:"login_at"`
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
		OK:       true,
		Teacher:  room,
		Reasons:  map[string]int{},
		Students: make([]BoardStudent, 0),
		Classes:  make([]BoardClass, 0),
		Events:   make([]Event, 0),
		TS:       now,
	}
	for _, k := range reasonKeys {
		b.Reasons[k] = 0
	}

	r := s.roomLocked(room)
	if r == nil {
		return b
	}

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
		if done == 3 {
			b.Finished++
		}
		b.TotalAnswers += st.Read.Total
		for _, k := range reasonKeys {
			b.Reasons[k] += st.Reasons[k]
		}
		b.Students = append(b.Students, BoardStudent{
			SID: sid, No: st.No, Name: st.Name, Class: st.Class,
			Progress: st.Progress, Done: done,
			Total: st.Read.Total, Right: st.Read.Right, Best: st.Read.Best,
			Rate: rate, Active: active, LastActive: st.LastActive, LoginAt: st.LoginAt,
		})

		c := classes[st.Class]
		if c == nil {
			c = &BoardClass{Class: st.Class}
			classes[st.Class] = c
		}
		c.Count++
		if done == 3 {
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
			rows = append(rows, st)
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
	b.WriteString("班级,学号,姓名,签到时间,结构认知,模拟调零,读数练习,答题数,答对数,正确率,最长连对")
	for _, k := range reasonKeys {
		b.WriteString(",")
		b.WriteString(reasonLabels[k])
	}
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
		b.WriteString(csvCell(done(st.Progress.Struct)) + ",")
		b.WriteString(csvCell(done(st.Progress.Zero)) + ",")
		b.WriteString(csvCell(done(st.Progress.Read)) + ",")
		b.WriteString(fmt.Sprintf("%d,%d,%s,%d", st.Read.Total, st.Read.Right, rate, st.Read.Best))
		for _, k := range reasonKeys {
			b.WriteString(fmt.Sprintf(",%d", st.Reasons[k]))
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
