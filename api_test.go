package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testAdminPass = "adminpass123"

func newTestAPI(t *testing.T) (*Store, *httptest.Server) {
	t.Helper()
	st, err := NewStore(filepath.Join(t.TempDir(), "data.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(st.Close)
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

// tryCall 和 call 一样发请求，但把错误当返回值：并发测试里不能从子协程调 t.Fatal。
func tryCall(ts *httptest.Server, method, path, token string, body any) (int, map[string]any, error) {
	var rdr io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return resp.StatusCode, nil, fmt.Errorf("解析响应失败: %w（body=%q）", err, raw)
		}
	}
	return resp.StatusCode, out, nil
}

/* ---------------------------------------------------------------- 读数题量 */

// 老师设置本堂课读数题量：看板、学生签到、学生上报三处都要透传。
func TestReadTargetSettingsAPI(t *testing.T) {
	_, ts := newTestAPI(t)
	adminTok := loginAs(t, ts, "admin", testAdminPass)

	getTarget := func(tok string) int {
		t.Helper()
		code, body := call(t, ts, "GET", "/api/board", tok, nil)
		if code != 200 {
			t.Fatalf("看板返回 %d: %v", code, body)
		}
		v, ok := body["read_target"].(float64)
		if !ok {
			t.Fatalf("看板没有透传 read_target: %v", body)
		}
		return int(v)
	}

	if got := getTarget(adminTok); got != defaultReadTarget {
		t.Fatalf("默认题量应为 %d，实际 %d", defaultReadTarget, got)
	}

	// 未登录不能改
	if code, _ := call(t, ts, "POST", "/api/settings", "", map[string]any{"read_target": 10}); code != 401 {
		t.Fatalf("未登录设置题量应 401，实际 %d", code)
	}

	code, body := call(t, ts, "POST", "/api/settings", adminTok, map[string]any{"read_target": 10})
	if code != 200 {
		t.Fatalf("设置题量失败: %d %v", code, body)
	}
	if v, _ := body["read_target"].(float64); int(v) != 10 {
		t.Fatalf("设置接口应回显 10，实际 %v", body["read_target"])
	}
	if got := getTarget(adminTok); got != 10 {
		t.Fatalf("看板题量应为 10，实际 %d", got)
	}

	// 学生签到拿到的就是老师设的题量
	code, sbody := call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": "admin", "cls": "机械2451", "no": "01", "name": "张三",
	})
	if code != 200 {
		t.Fatalf("学生签到失败: %d %v", code, sbody)
	}
	if v, _ := sbody["read_target"].(float64); int(v) != 10 {
		t.Fatalf("签到响应应带 read_target=10，实际 %v", sbody["read_target"])
	}
	sid, _ := sbody["sid"].(string)

	// 上报也回传当前题量，学生端中途能跟上
	code, rbody := call(t, ts, "POST", "/api/report", "", map[string]any{
		"teacher": "admin", "sid": sid,
		"read": map[string]int{"total": 3, "right": 2},
	})
	if code != 200 {
		t.Fatalf("上报失败: %d %v", code, rbody)
	}
	if v, _ := rbody["read_target"].(float64); int(v) != 10 {
		t.Fatalf("上报响应应带 read_target=10，实际 %v", rbody["read_target"])
	}

	// 0 = 不限题数
	if code, body := call(t, ts, "POST", "/api/settings", adminTok, map[string]any{"read_target": 0}); code != 200 {
		t.Fatalf("设为不限题数失败: %d %v", code, body)
	}
	if got := getTarget(adminTok); got != 0 {
		t.Fatalf("不限题数应为 0，实际 %d", got)
	}

	// 非法值
	for _, bad := range []int{-1, readTargetMax + 1} {
		if code, _ := call(t, ts, "POST", "/api/settings", adminTok, map[string]any{"read_target": bad}); code != 400 {
			t.Fatalf("read_target=%d 应 400，实际 %d", bad, code)
		}
	}
	if code, _ := call(t, ts, "POST", "/api/settings", adminTok, map[string]any{}); code != 400 {
		t.Fatalf("缺 read_target 应 400，实际 %d", code)
	}

	// 别的老师的房间不受影响
	if code, body := call(t, ts, "POST", "/api/users", adminTok, map[string]any{
		"username": "老师乙", "password": "teacher12345", "role": "user",
	}); code != 200 {
		t.Fatalf("建老师失败: %d %v", code, body)
	}
	tok2 := loginAs(t, ts, "老师乙", "teacher12345")
	if got := getTarget(tok2); got != defaultReadTarget {
		t.Fatalf("新老师应还是默认 %d，实际 %d", defaultReadTarget, got)
	}
}

/* ---------------------------------------------------------------- 并发压测 */

// 模拟 80 名学生的真实课堂：并发签到 + 每人数次上报，老师端同时高频轮询看板。
// 断言：所有请求正常返回、没有丢数据、落盘后一个不少。配合 -race 跑。
func TestConcurrentClassLoad(t *testing.T) {
	st, ts := newTestAPI(t)
	teacherTok := loginAs(t, ts, "admin", testAdminPass)

	const students = 80
	const reportsPerStudent = 5

	// 老师先把题量改一下，顺带压一压设置接口
	if code, body, err := tryCall(ts, "POST", "/api/settings", teacherTok, map[string]any{"read_target": 10}); err != nil || code != 200 {
		t.Fatalf("设置题量失败: code=%d err=%v body=%v", code, err, body)
	}

	var badCalls int64
	var pollCount int64

	// 老师端高频轮询看板，直到学生全部结束后再停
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
			}
			code, body, err := tryCall(ts, "GET", "/api/board", teacherTok, nil)
			if err != nil || code != 200 {
				atomic.AddInt64(&badCalls, 1)
				t.Errorf("轮询看板失败: code=%d err=%v", code, err)
				return
			}
			// 每个学生都要带错因明细字段，前端才好点开看
			if vals, ok := body["students"].([]any); ok {
				for _, raw := range vals {
					if m, ok := raw.(map[string]any); ok {
						if _, exists := m["reasons"]; !exists {
							t.Errorf("看板学生缺 reasons 字段: %v", m)
						}
						if _, exists := m["wrong"]; !exists {
							t.Errorf("看板学生缺 wrong 字段: %v", m)
						}
					}
				}
			}
			atomic.AddInt64(&pollCount, 1)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	sids := make([]string, students)
	var wg sync.WaitGroup
	for i := 0; i < students; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("学生%02d", i)
			code, body, err := tryCall(ts, "POST", "/api/login", "", map[string]any{
				"teacher": "admin", "cls": "机械2451", "no": fmt.Sprintf("%02d", i+1), "name": name,
			})
			if err != nil || code != 200 {
				atomic.AddInt64(&badCalls, 1)
				t.Errorf("学生 %s 签到失败: code=%d err=%v body=%v", name, code, err, body)
				return
			}
			sid, _ := body["sid"].(string)
			if sid == "" {
				atomic.AddInt64(&badCalls, 1)
				t.Errorf("学生 %s 没拿到 sid: %v", name, body)
				return
			}
			if v, ok := body["read_target"].(float64); !ok || int(v) != 10 {
				t.Errorf("学生 %s 签到没拿到题量: %v", name, body["read_target"])
			}
			sids[i] = sid

			for step := 1; step <= reportsPerStudent; step++ {
				// 进度、成绩、错因子项都压一遍
				payload := map[string]any{
					"teacher": "admin",
					"sid":     sid,
					"progress": map[string]bool{
						"struct": step >= 1,
						"zero":   step >= 2,
						"read":   step >= 3,
					},
					"read":    map[string]int{"total": step, "right": step / 2, "best": step / 2},
					"reasons": map[string]int{"dir": 1, "scale": 1},
				}
				code, rbody, err := tryCall(ts, "POST", "/api/report", "", payload)
				if err != nil || code != 200 {
					atomic.AddInt64(&badCalls, 1)
					t.Errorf("学生 %s 第 %d 次上报失败: code=%d err=%v body=%v", name, step, code, err, rbody)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(stopPoll)
	pollWg.Wait()

	if n := atomic.LoadInt64(&badCalls); n != 0 {
		t.Fatalf("并发期间有 %d 个请求失败", n)
	}
	if n := atomic.LoadInt64(&pollCount); n < 3 {
		t.Fatalf("看板轮询次数太少（%d），压测没跑起来", n)
	}

	// 数据一条都不能丢
	code, board := call(t, ts, "GET", "/api/board", teacherTok, nil)
	if code != 200 {
		t.Fatalf("最终看板 %d: %v", code, board)
	}
	if got := int(board["count"].(float64)); got != students {
		t.Fatalf("看板应有 %d 人，实际 %d", students, got)
	}
	if got := int(board["total_answers"].(float64)); got != students*reportsPerStudent {
		t.Fatalf("总答题数应为 %d，实际 %d", students*reportsPerStudent, got)
	}
	if got := int(board["read_target"].(float64)); got != 10 {
		t.Fatalf("看板题量应为 10，实际 %d", got)
	}
	// 每人 total=5 / right=2 → 正确率 40%
	if got := int(board["avg_rate"].(float64)); got != 40 {
		t.Fatalf("平均正确率应为 40，实际 %d", got)
	}
	// 错因汇总：每人都报了 dir=1、scale=1
	reasons, _ := board["reasons"].(map[string]any)
	if got := int(reasons["dir"].(float64)); got != students {
		t.Fatalf("方向判反应累计 %d 次，实际 %d", students, got)
	}
	if got := int(reasons["scale"].(float64)); got != students {
		t.Fatalf("数量级读错应累计 %d 次，实际 %d", students, got)
	}

	studentsOut, _ := board["students"].([]any)
	seen := map[string]bool{}
	for _, raw := range studentsOut {
		m := raw.(map[string]any)
		sid, _ := m["sid"].(string)
		if sid == "" || seen[sid] {
			t.Fatalf("看板出现空 sid 或重复 sid: %v", m)
		}
		seen[sid] = true
		if got := int(m["total"].(float64)); got != reportsPerStudent {
			t.Fatalf("学生 %v 答题数应为 %d，实际 %d", m["name"], reportsPerStudent, got)
		}
		if got := int(m["right"].(float64)); got != reportsPerStudent/2 {
			t.Fatalf("学生 %v 答对数应为 %d，实际 %d", m["name"], reportsPerStudent/2, got)
		}
		if got := int(m["wrong"].(float64)); got != reportsPerStudent-reportsPerStudent/2 {
			t.Fatalf("学生 %v 错题数应为 %d，实际 %d", m["name"], reportsPerStudent-reportsPerStudent/2, got)
		}
		rs, ok := m["reasons"].(map[string]any)
		if !ok || len(rs) != len(reasonKeys) {
			t.Fatalf("学生 %v 的错因明细不全: %v", m["name"], m["reasons"])
		}
		if int(rs["dir"].(float64)) != 1 {
			t.Fatalf("学生 %v 的方向判反应为 1 次，实际 %v", m["name"], rs["dir"])
		}
	}
	for i := 0; i < students; i++ {
		if !seen[sids[i]] {
			t.Fatalf("第 %d 个学生（%s）从看板上消失了", i, sids[i])
		}
	}

	// 落盘后重新读文件，确认异步合并写入没丢人
	if err := st.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	raw, err := os.ReadFile(st.Path())
	if err != nil {
		t.Fatalf("读数据文件: %v", err)
	}
	var f fileData
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("解析数据文件: %v", err)
	}
	room := f.Rooms["admin"]
	if room == nil {
		t.Fatal("数据文件里没有 admin 房间")
	}
	if len(room.Students) != students {
		t.Fatalf("落盘后只剩 %d 个学生，期望 %d", len(room.Students), students)
	}
	for _, stu := range room.Students {
		if stu.Read.Total != reportsPerStudent || stu.Read.Right != reportsPerStudent/2 {
			t.Fatalf("落盘的学生成绩不对: %+v", stu.Read)
		}
	}
	if room.ReadTarget != 10 {
		t.Fatalf("落盘应保存题量 10，实际 %d", room.ReadTarget)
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
	if !strings.Contains(text, "班级,学号,姓名,签到时间,课前预习,课前简答,课中视频") {
		t.Fatalf("CSV 表头不对: %s", text)
	}
}

func TestPreAndVideoProgressAndCSV(t *testing.T) {
	_, ts := newTestAPI(t)
	adminTok := loginAs(t, ts, "admin", testAdminPass)

	code, loginBody := call(t, ts, "POST", "/api/login", "", map[string]any{
		"teacher": "admin", "cls": "数控2401", "no": "08", "name": "周明",
	})
	if code != 200 {
		t.Fatalf("签到失败: %d %v", code, loginBody)
	}
	sid, _ := loginBody["sid"].(string)

	// 先只报课前与课中视频，不应算全完成
	code, _ = call(t, ts, "POST", "/api/report", "", map[string]any{
		"teacher":    "admin",
		"sid":        sid,
		"progress":   map[string]bool{"pre": true, "video": true},
		"pre_answer": "=百分表、表杆、测头、定心桥",
	})
	if code != 200 {
		t.Fatalf("上报失败: %d", code)
	}
	_, b1 := call(t, ts, "GET", "/api/board", adminTok, nil)
	if got := int(b1["finished"].(float64)); got != 0 {
		t.Fatalf("仅完成 2 项不应算全完成，实际 finished=%d", got)
	}

	// 补齐其余 3 项，共 5 项全完成
	code, _ = call(t, ts, "POST", "/api/report", "", map[string]any{
		"teacher":  "admin",
		"sid":      sid,
		"progress": map[string]bool{"pre": true, "video": true, "struct": true, "zero": true, "read": true},
	})
	if code != 200 {
		t.Fatalf("二次上报失败: %d", code)
	}
	_, b2 := call(t, ts, "GET", "/api/board", adminTok, nil)
	if got := int(b2["finished"].(float64)); got != 1 {
		t.Fatalf("5 项全完成应 finished=1，实际 %d", got)
	}
	studentsOut := b2["students"].([]any)
	stu := studentsOut[0].(map[string]any)
	if got, _ := stu["pre_answer"].(string); got != "=百分表、表杆、测头、定心桥" {
		t.Fatalf("pre_answer 不对: %q", got)
	}

	// 导出 CSV 必须包含新列并对公式前缀做中和
	req, _ := http.NewRequest("GET", ts.URL+"/api/export.csv", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text := string(mustReadAll(t, resp.Body))
	if !strings.Contains(text, "'=百分表、表杆、测头、定心桥") {
		t.Fatalf("课前简答未导出或未中和公式注入: %s", text)
	}
}
