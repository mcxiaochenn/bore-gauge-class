package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

const testAdminPass = "adminpass123"

func newTestAPI(t *testing.T) (*Store, *httptest.Server) {
	t.Helper()
	st, err := NewStore(filepath.Join(t.TempDir(), "data.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	enc, err := hashPassword(testAdminPass)
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	if _, err := st.SeedAdmin("admin", enc); err != nil {
		t.Fatalf("SeedAdmin: %v", err)
	}
	srv := newServer(st)
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	return st, ts
}

func call(t *testing.T, ts *httptest.Server, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

func loginAs(t *testing.T, ts *httptest.Server, user, pass string) string {
	t.Helper()
	code, body := call(t, ts, "POST", "/api/auth/login", "", map[string]string{
		"username": user, "password": pass,
	})
	if code != 200 {
		t.Fatalf("登录 %s 失败: %d %v", user, code, body)
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		t.Fatalf("登录 %s 没拿到 token: %v", user, body)
	}
	return tok
}

func TestAuthRequired(t *testing.T) {
	_, ts := newTestAPI(t)

	if code, _ := call(t, ts, "GET", "/api/board", "", nil); code != 401 {
		t.Fatalf("无 token 访问看板应 401，实际 %d", code)
	}
	if code, _ := call(t, ts, "GET", "/api/board", "bogus", nil); code != 401 {
		t.Fatalf("假 token 应 401，实际 %d", code)
	}
	if code, _ := call(t, ts, "POST", "/api/auth/login", "", map[string]string{
		"username": "admin", "password": "wrongpass1",
	}); code != 401 {
		t.Fatalf("错误密码应 401，实际 %d", code)
	}
	loginAs(t, ts, "admin", testAdminPass)
}

func TestTeacherIsolationAndAdminOnly(t *testing.T) {
	_, ts := newTestAPI(t)
	adminTok := loginAs(t, ts, "admin", testAdminPass)

	if code, body := call(t, ts, "POST", "/api/users", adminTok, map[string]any{
		"username": "机械2451", "password": "teacher12345",
	}); code != 200 {
		t.Fatalf("建老师失败: %d %v", code, body)
	}
	teacherTok := loginAs(t, ts, "机械2451", "teacher12345")

	// 学生签到到老师房间
	code, body := call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": "机械2451", "cls": "机械2451", "no": "01", "name": "王五",
	})
	if code != 200 {
		t.Fatalf("学生签到失败: %d %v", code, body)
	}
	sid, _ := body["sid"].(string)

	// 老师看得到，admin 看不到
	if code, body := call(t, ts, "GET", "/api/board", teacherTok, nil); code != 200 || int(body["count"].(float64)) != 1 {
		t.Fatalf("老师看板应有 1 人: %d %v", code, body)
	}
	if code, body := call(t, ts, "GET", "/api/board", adminTok, nil); code != 200 || int(body["count"].(float64)) != 0 {
		t.Fatalf("admin 不该看到别人的学生: %d %v", code, body)
	}

	// 学生上报也隔离
	code, _ = call(t, ts, "POST", "/api/report", "", map[string]any{
		"teacher": "机械2451", "sid": sid,
		"progress": map[string]bool{"struct": true},
	})
	if code != 200 {
		t.Fatalf("上报失败: %d", code)
	}

	// 非管理员不能管用户
	if code, _ := call(t, ts, "GET", "/api/users", teacherTok, nil); code != 403 {
		t.Fatalf("非管理员访问用户列表应 403，实际 %d", code)
	}
	// 不能删自己
	if code, _ := call(t, ts, "POST", "/api/users/delete", adminTok, map[string]string{
		"username": "admin",
	}); code != 400 {
		t.Fatalf("删自己应 400，实际 %d", code)
	}
}

func TestStudentNeedsValidTeacher(t *testing.T) {
	_, ts := newTestAPI(t)

	code, body := call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": "不存在的老师", "cls": "机械2451", "name": "张三",
	})
	if code != 404 || body["error"] != "unknown_teacher" {
		t.Fatalf("未知老师应 404 unknown_teacher，实际 %d %v", code, body)
	}

	code, _ = call(t, ts, "POST", "/api/login", "", map[string]any{
		"cls": "机械2451", "name": "张三",
	})
	if code != 400 {
		t.Fatalf("缺 teacher 应 400，实际 %d", code)
	}
}

func TestDeleteTeacherInvalidatesEverything(t *testing.T) {
	_, ts := newTestAPI(t)
	adminTok := loginAs(t, ts, "admin", testAdminPass)

	call(t, ts, "POST", "/api/users", adminTok, map[string]any{
		"username": "t1", "password": "teacher12345",
	})
	t1Tok := loginAs(t, ts, "t1", "teacher12345")

	_, body := call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": "t1", "cls": "机械2451", "name": "李四",
	})
	sid, _ := body["sid"].(string)

	if code, _ := call(t, ts, "POST", "/api/users/delete", adminTok, map[string]string{"username": "t1"}); code != 200 {
		t.Fatalf("删老师失败: %d", code)
	}
	// 旧 session 立刻失效
	if code, _ := call(t, ts, "GET", "/api/board", t1Tok, nil); code != 401 {
		t.Fatalf("删号后旧 token 应 401，实际 %d", code)
	}
	// 学生页面还在刷的话，收到 unknown_teacher
	code, body := call(t, ts, "POST", "/api/report", "", map[string]any{
		"teacher": "t1", "sid": sid,
	})
	if code != 404 || body["error"] != "unknown_teacher" {
		t.Fatalf("删号后上报应 404 unknown_teacher，实际 %d %v", code, body)
	}
}

func TestCORSAllowsAuthorization(t *testing.T) {
	_, ts := newTestAPI(t)

	req, _ := http.NewRequest("OPTIONS", ts.URL+"/api/board", nil)
	req.Header.Set("Origin", "https://class.mcxiaochen.top")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "authorization")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 204 {
		t.Fatalf("预检应 204，实际 %d", resp.StatusCode)
	}
	allow := strings.ToLower(resp.Header.Get("Access-Control-Allow-Headers"))
	if !strings.Contains(allow, "authorization") {
		t.Fatalf("预检没放行 Authorization: %q", allow)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") == "" {
		t.Fatal("缺少 Access-Control-Allow-Origin")
	}
}

func TestExportCSVIsScoped(t *testing.T) {
	_, ts := newTestAPI(t)
	adminTok := loginAs(t, ts, "admin", testAdminPass)

	call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": "admin", "cls": "机械2451", "no": "07", "name": "赵六",
	})

	req, _ := http.NewRequest("GET", ts.URL+"/api/export.csv", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != 200 {
		t.Fatalf("导出应 200，实际 %d", resp.StatusCode)
	}
	if !bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("CSV 缺 UTF-8 BOM")
	}
	text := string(raw)
	if !strings.Contains(text, "赵六") || !strings.Contains(text, "机械2451") {
		t.Fatalf("CSV 没有这个学生的数据: %s", text)
	}
	if !strings.Contains(text, "班级,学号,姓名") {
		t.Fatalf("CSV 表头不对: %s", text)
	}
}
