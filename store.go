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
	maxEvents    = 200 // 课堂动态在内存里最多保留多少条
	boardEvents  = 40  // 看板一次返回多少条
	onlineWindow = 120 * time.Second
)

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

// ErrUnknownSID 表示签到记录不存在，通常是老师刚清空过本堂课数据。
var ErrUnknownSID = errors.New("unknown sid")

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

// Store 是本堂课的全部状态：学生记录 + 动态流，落盘到单个 JSON 文件。
type Store struct {
	mu       sync.Mutex
	path     string
	students map[string]*Student
	events   []Event
}

// NewStore 读取数据文件。文件不存在视为全新课堂；
// 文件损坏则直接报错，而不是静默清空——那样会连同旧数据一起丢掉。
func NewStore(path string) (*Store, error) {
	s := &Store{path: path, students: map[string]*Student{}}

	buf, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(buf, &s.students); err != nil {
			return nil, fmt.Errorf("%s 解析失败：%v\n请修复该文件，或先把它改名备份再用空文件启动", path, err)
		}
		if s.students == nil {
			s.students = map[string]*Student{}
		}
		for sid, st := range s.students {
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
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, err
	}
	return s, nil
}

func (s *Store) Path() string { return s.path }

// saveLocked 原子写：先写 .tmp 再 rename，失败时保留旧文件和 .bak。
func (s *Store) saveLocked() error {
	buf, err := json.MarshalIndent(s.students, "", "  ")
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

func (s *Store) pushLocked(e Event) {
	s.events = append([]Event{e}, s.events...)
	if len(s.events) > maxEvents {
		s.events = s.events[:maxEvents]
	}
}

// Login 按「班级+学号」优先、其次「班级+姓名」复用已有记录，
// 这样同一学生换手机重新签到不会变成两个人，同班重名的学生填了学号也不会被合并。
func (s *Store) Login(class, no, name string) (sid string, isNew bool, err error) {
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()

	for k, st := range s.students {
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

	sid = s.newSIDLocked()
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
	s.students[sid] = st

	if err := s.saveLocked(); err != nil {
		return sid, true, err
	}
	who := name
	if no != "" {
		who = no + " " + name
	}
	s.pushLocked(Event{Kind: "join", Text: fmt.Sprintf("%s %s 扫码签到", class, who), TS: now})
	return sid, true, nil
}

func (s *Store) newSIDLocked() string {
	for {
		sid := randToken(6)
		if _, exists := s.students[sid]; !exists {
			return sid
		}
	}
}

// Report 合并一次学生上报。进度只进不退，成绩与错因取最大值：
// 学生换手机后本地计数从零开始，也不会把服务器上的成绩冲掉。
func (s *Store) Report(sid string, p *Progress, rd *ReadStats, reasons map[string]int) ([]Event, error) {
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.students[sid]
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
		s.pushLocked(e)
	}
	return events, nil
}

// Reset 清空本堂课的全部数据。
func (s *Store) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.students = map[string]*Student{}
	s.events = nil
	return s.saveLocked()
}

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

// Board 汇总全班数据。
func (s *Store) Board() Board {
	now := nowMS()
	s.mu.Lock()
	defer s.mu.Unlock()

	b := Board{
		OK:       true,
		Reasons:  map[string]int{},
		Students: make([]BoardStudent, 0, len(s.students)),
		Classes:  make([]BoardClass, 0, 4),
		Events:   make([]Event, 0, boardEvents),
		TS:       now,
	}
	for _, k := range reasonKeys {
		b.Reasons[k] = 0
	}

	classes := map[string]*BoardClass{}
	for sid, st := range s.students {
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

	n := len(s.events)
	if n > boardEvents {
		n = boardEvents
	}
	b.Events = append(b.Events, s.events[:n]...)
	return b
}

// CSV 导出全班成绩，带 UTF-8 BOM，Excel 直接打开中文不乱码。
func (s *Store) CSV() []byte {
	s.mu.Lock()
	rows := make([]*Student, 0, len(s.students))
	for _, st := range s.students {
		rows = append(rows, st)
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

func csvCell(v string) string {
	if strings.ContainsAny(v, ",\"\n\r") {
		return `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
	}
	return v
}

func nowMS() int64 { return time.Now().UnixMilli() }

func fmtTS(ms int64) string {
	return time.UnixMilli(ms).Format("2006-01-02 15:04:05")
}
