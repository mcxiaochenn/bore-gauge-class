package main

import "testing"

func TestPasswordHash(t *testing.T) {
	enc, err := hashPassword("Luyichen2009@!@!")
	if err != nil {
		t.Fatalf("hashPassword: %v", err)
	}
	if !verifyPassword(enc, "Luyichen2009@!@!") {
		t.Fatal("正确口令校验失败")
	}
	if verifyPassword(enc, "Luyichen2009@!@") {
		t.Fatal("差一个字符也被放过了")
	}
	// 同一个口令两次哈希必须不同（随机盐）
	enc2, _ := hashPassword("Luyichen2009@!@!")
	if enc == enc2 {
		t.Fatal("两次哈希结果相同，盐没生效")
	}
	if !verifyPassword(enc2, "Luyichen2009@!@!") {
		t.Fatal("第二个哈希校验失败")
	}
}

func TestVerifyPasswordRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "plain", "pbkdf2-sha256$0$x$y", "md5$1$a$b", "pbkdf2-sha256$abc$a$b"} {
		if verifyPassword(s, "x") {
			t.Fatalf("非法哈希串被接受: %q", s)
		}
	}
}

func TestSessionLifecycle(t *testing.T) {
	s := newSessionStore()
	tok := s.create("admin")
	if name, ok := s.lookup(tok); !ok || name != "admin" {
		t.Fatalf("查不到刚建的会话: %q %v", name, ok)
	}
	if _, ok := s.lookup("bogus"); ok {
		t.Fatal("不存在的 token 被接受")
	}
	s.drop(tok)
	if _, ok := s.lookup(tok); ok {
		t.Fatal("drop 之后还能用")
	}

	a := s.create("t1")
	b := s.create("t1")
	s.dropUser("t1")
	if _, ok := s.lookup(a); ok {
		t.Fatal("dropUser 之后 a 还能用")
	}
	if _, ok := s.lookup(b); ok {
		t.Fatal("dropUser 之后 b 还能用")
	}
}

func TestLoginLimiter(t *testing.T) {
	l := newLoginLimiter()
	if ok, _ := l.allowed("admin"); !ok {
		t.Fatal("初始状态应该放行")
	}
	for i := 0; i < loginMaxFail; i++ {
		l.fail("admin")
	}
	ok, wait := l.allowed("admin")
	if ok {
		t.Fatal("连续失败后仍放行")
	}
	if wait <= 0 {
		t.Fatalf("应该给出重试窗口，实际 %d", wait)
	}
	if ok2, _ := l.allowed("other"); !ok2 {
		t.Fatal("限流应该只针对这个用户名")
	}
	l.reset("admin")
	if ok3, _ := l.allowed("admin"); !ok3 {
		t.Fatal("reset 之后应该放行")
	}
}

func TestTeacherCodec(t *testing.T) {
	for _, name := range []string{"admin", "机械2451", "老师-01", "a_b"} {
		code := encodeTeacher(name)
		got, ok := decodeTeacher(code)
		if !ok || got != name {
			t.Fatalf("%q 编解码失败: %q %v", name, got, ok)
		}
		for _, c := range code {
			if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
				t.Fatalf("%q 的编码不是 URL 安全字符: %q", name, code)
			}
		}
	}
	if _, ok := decodeTeacher("!!!"); ok {
		t.Fatal("非法编码被接受了")
	}
}

func TestValidators(t *testing.T) {
	ok := []string{"admin", "机械2451", "a_b", "A-1", "老师"}
	for _, s := range ok {
		if !validUsername(s) {
			t.Fatalf("%q 应该合法", s)
		}
	}
	bad := []string{"", "a", "带 空格", "a/b", "a?b", "超长超长超长超长超长超长超长超长超长超长超长"}
	for _, s := range bad {
		if validUsername(s) {
			t.Fatalf("%q 应该被拒绝", s)
		}
	}
	if validPassword("1234567") {
		t.Fatal("7 位密码应被拒绝")
	}
	if !validPassword("12345678") {
		t.Fatal("8 位密码应通过")
	}
}
