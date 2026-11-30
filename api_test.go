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

// owner / admin / user 三级权限矩阵。
func TestRoleMatrix(t *testing.T) {
	_, ts := newTestAPI(t)
	ownerTok := loginAs(t, ts, "admin", testAdminPass)

	// owner 建 admin
	if code, body := call(t, ts, "POST", "/api/users", ownerTok, map[string]any{
		"username": "管理员甲", "password": "adminpass999", "role": "admin",
	}); code != 200 {
		t.Fatalf("owner 建 admin 失败: %d %v", code, body)
	}
	adminTok := loginAs(t, ts, "管理员甲", "adminpass999")

	// owner 建 user
	if code, body := call(t, ts, "POST", "/api/users", ownerTok, map[string]any{
		"username": "张老师", "password": "userpass999", "role": "user",
	}); code != 200 {
		t.Fatalf("owner 建 user 失败: %d %v", code, body)
	}
	userTok := loginAs(t, ts, "张老师", "userpass999")

	// 不能建第二个 owner
	if code, _ := call(t, ts, "POST", "/api/users", ownerTok, map[string]any{
		"username": "另一个owner", "password": "password123", "role": "owner",
	}); code != 400 {
		t.Fatalf("不该允许建 owner，实际 %d", code)
	}
	// admin 不能建 admin
	if code, _ := call(t, ts, "POST", "/api/users", adminTok, map[string]any{
		"username": "管理员乙", "password": "password123", "role": "admin",
	}); code != 403 {
		t.Fatalf("admin 建 admin 应 403，实际 %d", code)
	}
	// admin 能建 user
	if code, _ := call(t, ts, "POST", "/api/users", adminTok, map[string]any{
		"username": "李老师", "password": "password123", "role": "user",
	}); code != 200 {
		t.Fatalf("admin 建 user 应成功，实际 %d", code)
	}
	// user 看不到用户列表
	if code, _ := call(t, ts, "GET", "/api/users", userTok, nil); code != 403 {
		t.Fatalf("user 访问用户列表应 403，实际 %d", code)
	}

	// admin 能重置 user 密码
	if code, body := call(t, ts, "POST", "/api/users/password", adminTok, map[string]string{
		"username": "张老师", "password": "resetpass1",
	}); code != 200 {
		t.Fatalf("admin 重置 user 密码失败: %d %v", code, body)
	}
	// 被重置的人立刻掉线
	if code, _ := call(t, ts, "GET", "/api/board", userTok, nil); code != 401 {
		t.Fatalf("重置密码后旧 token 应失效，实际 %d", code)
	}
	userTok = loginAs(t, ts, "张老师", "resetpass1")

	// admin 不能重置 admin / owner 的密码
	if code, _ := call(t, ts, "POST", "/api/users/password", adminTok, map[string]string{
		"username": "admin", "password": "password123",
	}); code != 403 {
		t.Fatalf("admin 改 owner 密码应 403，实际 %d", code)
	}
	if code, _ := call(t, ts, "POST", "/api/users/password", adminTok, map[string]string{
		"username": "管理员甲", "password": "password123",
	}); code != 400 {
		t.Fatalf("admin 改自己密码应提示走自助，实际 %d", code)
	}

	// owner 能重置 admin 的密码
	if code, body := call(t, ts, "POST", "/api/users/password", ownerTok, map[string]string{
		"username": "管理员甲", "password": "adminpass777",
	}); code != 200 {
		t.Fatalf("owner 重置 admin 密码失败: %d %v", code, body)
	}
	loginAs(t, ts, "管理员甲", "adminpass777")

	// 删 owner 一律拒绝
	if code, _ := call(t, ts, "POST", "/api/users/delete", ownerTok, map[string]string{
		"username": "admin",
	}); code != 400 {
		t.Fatalf("删 owner 应 400，实际 %d", code)
	}
	// owner 能删 user
	if code, _ := call(t, ts, "POST", "/api/users/delete", ownerTok, map[string]string{
		"username": "张老师",
	}); code != 200 {
		t.Fatalf("owner 删 user 应 200，实际 %d", code)
	}

	// admin 删不了 admin，但能删 user
	if code, _ := call(t, ts, "POST", "/api/users", ownerTok, map[string]any{
		"username": "管理员乙", "password": "password123", "role": "admin",
	}); code != 200 {
		t.Fatalf("owner 建第二个 admin 失败: %d", code)
	}
	adminTok2 := loginAs(t, ts, "管理员甲", "adminpass777")
	if code, _ := call(t, ts, "POST", "/api/users/delete", adminTok2, map[string]string{
		"username": "管理员乙",
	}); code != 403 {
		t.Fatalf("admin 删 admin 应 403，实际 %d", code)
	}
	if code, _ := call(t, ts, "POST", "/api/users", adminTok2, map[string]any{
		"username": "王老师", "password": "password123", "role": "user",
	}); code != 200 {
		t.Fatalf("admin 建 user 失败: %d", code)
	}
	if code, _ := call(t, ts, "POST", "/api/users/delete", adminTok2, map[string]string{
		"username": "王老师",
	}); code != 200 {
		t.Fatalf("admin 删 user 应 200，实际 %d", code)
	}
}

func TestChangePasswordRotatesSession(t *testing.T) {
	_, ts := newTestAPI(t)
	tok := loginAs(t, ts, "admin", testAdminPass)

	code, body := call(t, ts, "POST", "/api/auth/password", tok, map[string]string{
		"old_password": testAdminPass, "new_password": "newpass12345",
	})
	if code != 200 {
		t.Fatalf("改密码失败: %d %v", code, body)
	}
	newTok, _ := body["token"].(string)
	if newTok == "" || newTok == tok {
		t.Fatalf("改完密码应该换一张新 token，实际 %q", newTok)
	}
	// 旧 token 立刻失效（别的设备会被踢下线）
	if code, _ := call(t, ts, "GET", "/api/board", tok, nil); code != 401 {
		t.Fatalf("旧 token 应失效，实际 %d", code)
	}
	if code, _ := call(t, ts, "GET", "/api/board", newTok, nil); code != 200 {
		t.Fatalf("新 token 应可用，实际 %d", code)
	}
	// 旧密码登不进去，新密码可以
	if code, _ := call(t, ts, "POST", "/api/auth/login", "", map[string]string{
		"username": "admin", "password": testAdminPass,
	}); code != 401 {
		t.Fatalf("旧密码应该不能用，实际 %d", code)
	}
	loginAs(t, ts, "admin", "newpass12345")
}

// 导出 CSV 时必须中和公式注入，否则老师一用 Excel 打开就执行了学生填的公式。
func TestExportCSVFormulaInjection(t *testing.T) {
	_, ts := newTestAPI(t)
	adminTok := loginAs(t, ts, "admin", testAdminPass)

	call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": "admin", "cls": "=2+2", "no": "@SUM(1,2)",
		"name": `=HYPERLINK("http://evil","点我")`,
	})

	req, _ := http.NewRequest("GET", ts.URL+"/api/export.csv", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text := string(mustReadAll(t, resp.Body))

	if !strings.Contains(text, "'=2+2") {
		t.Fatalf("班级没被中和: %s", text)
	}
	if !strings.Contains(text, `"'@SUM(1,2)"`) {
		t.Fatalf("学号没被中和: %s", text)
	}
	if !strings.Contains(text, `"'=HYPERLINK`) {
		t.Fatalf("姓名没被中和: %s", text)
	}
	// 不允许出现裸的公式开头
	if strings.Contains(text, "\n=2+2") || strings.Contains(text, ",=2+2") {
		t.Fatalf("还有未中和的公式: %s", text)
	}
}

// 姓名里的换行/控制字符要清掉，避免污染 CSV 行和日志。
func TestClipStripsControlChars(t *testing.T) {
	_, ts := newTestAPI(t)
	call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": "admin", "cls": "机械2451", "name": "张\r\n三\x00",
	})
	adminTok := loginAs(t, ts, "admin", testAdminPass)
	_, body := call(t, ts, "GET", "/api/board", adminTok, nil)
	students, _ := body["students"].([]any)
	if len(students) != 1 {
		t.Fatalf("应该有 1 个学生: %v", body)
	}
	name, _ := students[0].(map[string]any)["name"].(string)
	if strings.ContainsAny(name, "\r\n\x00") {
		t.Fatalf("姓名里还残留控制字符: %q", name)
	}
	if name == "" {
		t.Fatalf("姓名被清空了")
	}
}

func TestSecurityHeaders(t *testing.T) {
	_, ts := newTestAPI(t)
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q", got)
	}
}

// 超长口令不该进入 PBKDF2。
func TestLoginRejectsHugePassword(t *testing.T) {
	_, ts := newTestAPI(t)
	code, _ := call(t, ts, "POST", "/api/auth/login", "", map[string]string{
		"username": "admin", "password": strings.Repeat("a", 4096),
	})
	if code != 400 {
		t.Fatalf("超长口令应 400，实际 %d", code)
	}
}

func mustReadAll(t *testing.T, r io.Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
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
