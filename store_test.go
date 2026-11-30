package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func tempStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data.json")
	st, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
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
	var f fileV2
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

// 两个老师的房间必须完全隔离。
func TestRoomIsolation(t *testing.T) {
	st, _ := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser("t1", mustHash(t, "teacher12345"), false); err != nil {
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
	if _, err := st.Report("admin", sid, nil, nil, nil); !errors.Is(err, ErrUnknownSID) {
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

func TestUserGuards(t *testing.T) {
	st, _ := tempStore(t)
	if _, err := st.SeedAdmin("admin", mustHash(t, "adminpass123")); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser("t1", mustHash(t, "teacher12345"), false); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser("t1", mustHash(t, "teacher12345"), false); !errors.Is(err, ErrUserExists) {
		t.Fatalf("重复建号应报 ErrUserExists，实际 %v", err)
	}
	if err := st.DeleteUser("admin", "admin"); !errors.Is(err, ErrDeleteSelf) {
		t.Fatalf("删自己应报 ErrDeleteSelf，实际 %v", err)
	}
	if err := st.DeleteUser("admin", "t1"); err != nil {
		t.Fatalf("删 t1 失败: %v", err)
	}
	if _, ok := st.User("t1"); ok {
		t.Fatal("t1 删完还在")
	}
	if err := st.DeleteUser("t1", "admin"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("删除最后一个管理员应被拒绝，实际 %v", err)
	}
}
