package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func tempStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data.json")
	st, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	// 落盘是异步的，测试结束先把后台协程停掉并收尾，避免写进已删除的临时目录。
	t.Cleanup(st.Close)
	return st, path
}

func mustHash(t *testing.T, pw string) string {
	t.Helper()
	enc, err := hashPassword(pw)
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	return enc
}

// v1 文件（扁平的 sid -> 学生）要能迁移成 v2 的 admin 房间。
func TestMigrationFromV1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	legacy := `{
	  "ABC123": {
	    "sid": "ABC123", "name": "张三", "cls": "机械2451",
	    "login_at": 1000, "last_active": 2000,
	    "progress": {"struct": true, "zero": false, "read": false},
	    "read": {"total": 3, "right": 2, "best": 1},
	    "reasons": {"dir": 1}
	  }
	}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(st.Close)

	r := st.rooms[defaultAdminUser]
	if r == nil {
		t.Fatalf("迁移后没有 %q 房间", defaultAdminUser)
	}
	got := r.Students["ABC123"]
	if got == nil || got.Name != "张三" {
		t.Fatalf("学生没迁过来: %+v", got)
	}
	if len(got.Reasons) != len(reasonKeys) {
		t.Fatalf("错因字段没补齐: %v", got.Reasons)
	}

	// 存回去应该是 v2 结构
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f fileData
	if err := json.Unmarshal(buf, &f); err != nil {
		t.Fatal(err)
	}
	if f.Version != fileVersion {
		t.Fatalf("落盘版本 %d，期望 %d", f.Version, fileVersion)
	}
	if f.Rooms["admin"] == nil || f.Rooms["admin"].Students["ABC123"] == nil {
		t.Fatalf("落盘后学生丢了: %s", buf)
	}
}

// v2（is_admin 两档）要升级成 v3 的三级角色，原管理员变 owner。
func TestMigrationFromV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	v2 := `{
	  "version": 2,
	  "users": {
	    "admin": {"username":"admin","pass":"pbkdf2-sha256$1$a$b","is_admin":true,"created_at":1,"pass_changed_at":1,"default_pass":true},
	    "t1":    {"username":"t1","pass":"pbkdf2-sha256$1$a$b","is_admin":false,"created_at":2,"pass_changed_at":2}
	  },
	  "rooms": {"admin": {"students": {}, "events": []}}
	}`
	if err := os.WriteFile(path, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(st.Close)
	if u, ok := st.User("admin"); !ok || u.Role != RoleOwner {
		t.Fatalf("原管理员应升级成 owner，实际 %+v", u)
	}
	if u, ok := st.User("t1"); !ok || u.Role != RoleUser {
		t.Fatalf("普通老师应保持 user，实际 %+v", u)
	}
}

// 两个老师的房间必须完全隔离。
func TestRoomIsolation(t *testing.T) {
	st, _ := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser("t1", mustHash(t, "teacher12345"), RoleUser); err != nil {
		t.Fatal(err)
	}

	sid, isNew, err := st.Login("t1", "机械2451", "01", "王五")
	if err != nil || !isNew {
		t.Fatalf("Login: %v %v", isNew, err)
	}

	if n := st.Board("t1").Count; n != 1 {
		t.Fatalf("t1 房间应有 1 人，实际 %d", n)
	}
	if n := st.Board("admin").Count; n != 0 {
		t.Fatalf("admin 房间不该看到 t1 的学生，实际 %d", n)
	}
	if _, err := st.Report("admin", sid, nil, nil, nil, ""); !errors.Is(err, ErrUnknownSID) {
		t.Fatalf("跨房间上报应该失败，实际 %v", err)
	}
	if _, _, err := st.Login("nobody", "机械2451", "", "李四"); !errors.Is(err, ErrUnknownTeacher) {
		t.Fatalf("不存在的老师应该报 ErrUnknownTeacher，实际 %v", err)
	}
}

// 同班同名复用记录；带学号则区分开。
func TestLoginReuse(t *testing.T) {
	st, _ := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}

	a, _, err := st.Login("admin", "机械2451", "", "张伟")
	if err != nil {
		t.Fatal(err)
	}
	b, isNew, err := st.Login("admin", "机械2451", "", "张伟")
	if err != nil || isNew || a != b {
		t.Fatalf("同名同班应复用: a=%s b=%s isNew=%v err=%v", a, b, isNew, err)
	}
	c, isNew, err := st.Login("admin", "机械2451", "12", "张伟")
	if err != nil || !isNew || c == a {
		t.Fatalf("带学号应区分: c=%s isNew=%v err=%v", c, isNew, err)
	}
}

// CSV 里的公式注入：以 = + - @ 开头的值必须被强制成文本。
func TestCSVCellFormulaGuard(t *testing.T) {
	cases := map[string]string{
		"=1+1":         "'=1+1",
		"+1":           "'+1",
		"-1":           "'-1",
		"@SUM(1)":      "'@SUM(1)",
		" =1+1":        "' =1+1",
		"\t=1+1":       "'\t=1+1",
		"正常姓名":         "正常姓名",
		"2026-11-30":   "2026-11-30",
		"a,b":          `"a,b"`,
		`he said "hi"`: `"he said ""hi"""`,
		"":             "",
	}
	for in, want := range cases {
		if got := csvCell(in); got != want {
			t.Fatalf("csvCell(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestUserGuards(t *testing.T) {
	st, _ := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	if u, ok := st.User("admin"); !ok || u.Role != RoleOwner {
		t.Fatalf("种子账号应该是 owner，实际 %+v", u)
	}
	if err := st.CreateUser("t1", mustHash(t, "teacher12345"), RoleUser); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser("t1", mustHash(t, "teacher12345"), RoleUser); !errors.Is(err, ErrUserExists) {
		t.Fatalf("重复建号应报 ErrUserExists，实际 %v", err)
	}
	// owner 不允许删除
	if err := st.DeleteUser("admin"); !errors.Is(err, ErrCannotDeleteOwner) {
		t.Fatalf("删 owner 应被拒绝，实际 %v", err)
	}
	if err := st.DeleteUser("t1"); err != nil {
		t.Fatalf("删 t1 失败: %v", err)
	}
	if _, ok := st.User("t1"); ok {
		t.Fatal("t1 删完还在")
	}
	if err := st.DeleteUser("nobody"); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("删不存在的账号应报 ErrUserNotFound，实际 %v", err)
	}
}

/* ---------------------------------------------------------------- 读数题量 */

// 新房间默认每轮 5 题，老师可以改成 0（不限）或别的档位，并立即落盘。
func TestReadTargetSetting(t *testing.T) {
	st, path := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}

	if got := st.ReadTarget("admin"); got != defaultReadTarget {
		t.Fatalf("新房间默认题量应该是 %d，实际 %d", defaultReadTarget, got)
	}
	if got := st.Board("admin").ReadTarget; got != defaultReadTarget {
		t.Fatalf("看板透传的默认题量应该是 %d，实际 %d", defaultReadTarget, got)
	}

	if err := st.SetReadTarget("admin", 10); err != nil {
		t.Fatalf("设置题量失败: %v", err)
	}
	if got := st.ReadTarget("admin"); got != 10 {
		t.Fatalf("设置后题量应为 10，实际 %d", got)
	}

	// 设置是同步落盘的：重开一个 Store 应该直接读到 10。
	st2, err := NewStore(path)
	if err != nil {
		t.Fatalf("重新加载: %v", err)
	}
	if got := st2.ReadTarget("admin"); got != 10 {
		t.Fatalf("重新加载后题量应为 10，实际 %d", got)
	}
	st2.Close()

	// 0 = 不限题数
	if err := st.SetReadTarget("admin", 0); err != nil {
		t.Fatalf("设为不限失败: %v", err)
	}
	if got := st.ReadTarget("admin"); got != 0 {
		t.Fatalf("不限题数应为 0，实际 %d", got)
	}

	if err := st.SetReadTarget("admin", -1); !errors.Is(err, ErrBadReadTarget) {
		t.Fatalf("负数应报 ErrBadReadTarget，实际 %v", err)
	}
	if err := st.SetReadTarget("admin", readTargetMax+1); !errors.Is(err, ErrBadReadTarget) {
		t.Fatalf("超上限应报 ErrBadReadTarget，实际 %v", err)
	}
	if err := st.SetReadTarget("nobody", 5); !errors.Is(err, ErrUnknownTeacher) {
		t.Fatalf("不存在的老师应报 ErrUnknownTeacher，实际 %v", err)
	}
}

// v3 老文件没有 read_target 字段，升级后必须落到默认 5 题，而不是被当成「不限」。
func TestMigrationFromV3GetsDefaultReadTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	v3 := `{
	  "version": 3,
	  "users": {
	    "admin": {"username":"admin","pass":"pbkdf2-sha256$1$a$b","role":"owner","created_at":1,"pass_changed_at":1}
	  },
	  "rooms": {"admin": {"students": {}, "events": []}}
	}`
	if err := os.WriteFile(path, []byte(v3), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(st.Close)

	if got := st.ReadTarget("admin"); got != defaultReadTarget {
		t.Fatalf("v3 升级后题量应为 %d，实际 %d", defaultReadTarget, got)
	}
}

/* ---------------------------------------------------------------- 异步落盘 */

// Login / Report 只在锁内改内存并置 dirty，真正的写盘由后台合并完成。
func TestLoginAndReportPersistOnFlush(t *testing.T) {
	st, path := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}

	sid, isNew, err := st.Login("admin", "机械2451", "01", "王五")
	if err != nil || !isNew {
		t.Fatalf("Login: isNew=%v err=%v", isNew, err)
	}

	// 登录不该同步写盘：改动只是被标记成 dirty 等后台合并。
	st.mu.Lock()
	dirty := st.dirty
	st.mu.Unlock()
	if !dirty {
		t.Fatal("登录后应该标记 dirty 等后台落盘")
	}

	if _, err := st.Report("admin", sid,
		&Progress{Pre: true, Video: true, Read: true},
		&ReadStats{Total: 6, Right: 4, Best: 3},
		map[string]int{"dir": 2, "scale": 1},
		"百分表、表杆、测头、定心桥",
	); err != nil {
		t.Fatalf("Report: %v", err)
	}

	if err := st.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	st.mu.Lock()
	stillDirty := st.dirty
	st.mu.Unlock()
	if stillDirty {
		t.Fatal("Flush 之后不应再是 dirty")
	}

	// 磁盘上必须真的存下来了
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f fileData
	if err := json.Unmarshal(buf, &f); err != nil {
		t.Fatal(err)
	}
	if f.Version != fileVersion {
		t.Fatalf("落盘版本 %d，期望 %d", f.Version, fileVersion)
	}
	room := f.Rooms["admin"]
	if room == nil || room.Students[sid] == nil {
		t.Fatalf("学生没有落盘: %s", buf)
	}
	if got := room.ReadTarget; got != defaultReadTarget {
		t.Fatalf("落盘应带上默认题量 %d，实际 %d", defaultReadTarget, got)
	}
	stored := room.Students[sid]
	if stored.Read.Total != 6 || stored.Read.Right != 4 || stored.Read.Best != 3 {
		t.Fatalf("成绩没落盘: %+v", stored.Read)
	}
	if stored.Reasons["dir"] != 2 || stored.Reasons["scale"] != 1 {
		t.Fatalf("错因没落盘: %v", stored.Reasons)
	}
	if !stored.Progress.Read || !stored.Progress.Pre || !stored.Progress.Video {
		t.Fatalf("模块进度没落盘: %+v", stored.Progress)
	}
	if stored.PreAnswer != "百分表、表杆、测头、定心桥" {
		t.Fatalf("课前简答没落盘: %q", stored.PreAnswer)
	}
}

// 只靠后台定时器也要能落盘：业务请求不触发同步写，500ms 的合并窗口负责兜底。
func TestBackgroundFlusherWritesWithoutFlush(t *testing.T) {
	st, path := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Login("admin", "机械2451", "01", "李四"); err != nil {
		t.Fatal(err)
	}
	// 这里刻意不调 Flush，只等后台窗口到点。
	deadline := time.Now().Add(3 * time.Second)
	for {
		buf, err := os.ReadFile(path)
		if err == nil {
			var f fileData
			if json.Unmarshal(buf, &f) == nil && f.Rooms["admin"] != nil &&
				len(f.Rooms["admin"].Students) == 1 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("等 3 秒后台协程还没把登录数据落盘")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Close 之后不能再落盘，但重复 Close 不能 panic。
func TestStoreCloseIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	st, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	// 有未落盘的改动时 Close 要先落盘
	if _, _, err := st.Login("admin", "机械2451", "", "张三"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st.Close()

	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f fileData
	if err := json.Unmarshal(buf, &f); err != nil {
		t.Fatal(err)
	}
	if n := len(f.Rooms["admin"].Students); n != 1 {
		t.Fatalf("Close 前应该把改动落盘，实际只有 %d 个学生", n)
	}

	if err := st.Flush(); !errors.Is(err, errStoreClosed) {
		t.Fatalf("Close 之后 Flush 应报 errStoreClosed，实际 %v", err)
	}
}

/* ---------------------------------------------------------------- 看板错因 */

// 看板要给每个学生带上错题数和完整的七类错因明细。
func TestBoardStudentWrongAndReasons(t *testing.T) {
	st, _ := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}

	sidA, _, err := st.Login("admin", "机械2451", "01", "甲")
	if err != nil {
		t.Fatal(err)
	}
	sidB, _, err := st.Login("admin", "机械2451", "02", "乙")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.Report("admin", sidA, nil, &ReadStats{Total: 10, Right: 6}, map[string]int{
		"dir": 2, "scale": 2,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Report("admin", sidB, nil, &ReadStats{Total: 5, Right: 5}, nil, ""); err != nil {
		t.Fatal(err)
	}

	b := st.Board("admin")
	if b.Count != 2 {
		t.Fatalf("看板应有 2 人，实际 %d", b.Count)
	}
	bySID := map[string]BoardStudent{}
	for _, s := range b.Students {
		bySID[s.SID] = s
	}

	a, ok := bySID[sidA]
	if !ok {
		t.Fatalf("看板里找不到甲: %+v", b.Students)
	}
	if a.Wrong != 4 {
		t.Fatalf("甲的错题数应为 10-6=4，实际 %d", a.Wrong)
	}
	if len(a.Reasons) != len(reasonKeys) {
		t.Fatalf("甲的错因应包含全部 %d 类，实际 %v", len(reasonKeys), a.Reasons)
	}
	if a.Reasons["dir"] != 2 || a.Reasons["scale"] != 2 || a.Reasons["nobig"] != 0 {
		t.Fatalf("甲的错因明细不对: %v", a.Reasons)
	}

	bb := bySID[sidB]
	if bb.Wrong != 0 {
		t.Fatalf("乙没有错题，Wrong 应为 0，实际 %d", bb.Wrong)
	}

	// 房间级汇总仍然按七类累加
	if b.Reasons["dir"] != 2 || b.Reasons["scale"] != 2 {
		t.Fatalf("房间错因汇总不对: %v", b.Reasons)
	}
}

/* ---------------------------------------------------------------- 并发 */

// Store 层的并发压测：大量并发签到 / 上报，同时有看板在反复读，
// 结束后 Flush 落盘再重新加载，确认一条数据都没丢。
func TestConcurrentStoreLoad(t *testing.T) {
	st, path := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}

	const students = 80
	const reportsPerStudent = 5

	sids := make([]string, students)
	var wg sync.WaitGroup

	// 老师端同时高频看板
	stopPoll := make(chan struct{})
	var pollWg sync.WaitGroup
	pollWg.Add(1)
	go func() {
		defer pollWg.Done()
		for {
			select {
			case <-stopPoll:
				return
			default:
				_ = st.Board("admin")
			}
		}
	}()

	for i := 0; i < students; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sid, isNew, err := st.Login("admin", "机械2451", "", "学生"+itoa(i))
			if err != nil || !isNew {
				t.Errorf("第 %d 个学生签到失败: isNew=%v err=%v", i, isNew, err)
				return
			}
			sids[i] = sid
			for step := 1; step <= reportsPerStudent; step++ {
				p := &Progress{Pre: true, Video: true, Struct: true, Zero: step > 1, Read: step > 3}
				rd := &ReadStats{Total: step, Right: step / 2, Best: step / 2}
				rs := map[string]int{"dir": 1, "scale": 1}
				if _, err := st.Report("admin", sid, p, rd, rs, "百分表、表杆"); err != nil {
					t.Errorf("第 %d 个学生第 %d 次上报失败: %v", i, step, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(stopPoll)
	pollWg.Wait()

	b := st.Board("admin")
	if b.Count != students {
		t.Fatalf("看板应有 %d 人，实际 %d", students, b.Count)
	}
	if b.TotalAnswers != students*reportsPerStudent {
		t.Fatalf("总答题数应为 %d，实际 %d", students*reportsPerStudent, b.TotalAnswers)
	}
	// 每人最后 total=5 / right=2，错题数 = 3
	wantWrong := students * (reportsPerStudent - reportsPerStudent/2)
	sumWrong := 0
	for _, s := range b.Students {
		if s.Total != reportsPerStudent || s.Right != reportsPerStudent/2 {
			t.Fatalf("学生 %s 成绩不对: total=%d right=%d", s.Name, s.Total, s.Right)
		}
		if s.Wrong != reportsPerStudent-reportsPerStudent/2 {
			t.Fatalf("学生 %s 错题数应为 3，实际 %d", s.Name, s.Wrong)
		}
		sumWrong += s.Wrong
	}
	if sumWrong != wantWrong {
		t.Fatalf("错题总数应为 %d，实际 %d", wantWrong, sumWrong)
	}
	if b.Reasons["dir"] != students || b.Reasons["scale"] != students {
		t.Fatalf("错因汇总不对: %v", b.Reasons)
	}

	// 落盘再读回来，一个都不能少
	if err := st.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	reloaded, err := NewStore(path)
	if err != nil {
		t.Fatalf("重新加载: %v", err)
	}
	defer reloaded.Close()
	if n := reloaded.Board("admin").Count; n != students {
		t.Fatalf("落盘后只剩 %d 个学生，期望 %d", n, students)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	p := len(b)
	for i > 0 {
		p--
		b[p] = byte('0' + i%10)
		i /= 10
	}
	return string(b[p:])
}
