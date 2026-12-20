package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
)

const maxBodyBytes = 64 << 10

// Server 是纯 API 服务：页面由静态托管（EdgeOne / CDN）提供，
// 这里只负责跨域、鉴权和数据。
type Server struct {
	store    *Store
	sessions *sessionStore
	limiter  *loginLimiter
	corsAll  bool     // 允许任意来源
	corsList []string // 白名单来源
}

func newServer(store *Store) *Server {
	return &Server{
		store:    store,
		sessions: newSessionStore(),
		limiter:  newLoginLimiter(),
		corsAll:  true, // 默认放行；main 会按 CORS_ORIGINS 覆盖
	}
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/ping", s.handlePing)

	// 学生端（不需要账号）
	mux.HandleFunc("POST /api/login", s.handleStudentLogin)
	mux.HandleFunc("POST /api/report", s.handleStudentReport)

	// 评价（按人）：自评/互评走学生 sid，师评走老师 Bearer Token
	mux.HandleFunc("GET /api/eval/rubric", s.handleEvalRubric)
	mux.HandleFunc("POST /api/eval/state", s.handleEvalState)
	mux.HandleFunc("POST /api/eval/self", s.handleEvalSelf)
	mux.HandleFunc("POST /api/eval/peer", s.handleEvalPeer)
	mux.HandleFunc("POST /api/eval/teacher", s.handleEvalTeacher)

	// 账号
	mux.HandleFunc("POST /api/auth/login", s.handleAuthLogin)
	mux.HandleFunc("GET /api/auth/me", s.handleAuthMe)
	mux.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("POST /api/auth/password", s.handleAuthPassword)

	// 管理员
	mux.HandleFunc("GET /api/users", s.handleUserList)
	mux.HandleFunc("POST /api/users", s.handleUserCreate)
	mux.HandleFunc("POST /api/users/delete", s.handleUserDelete)
	mux.HandleFunc("POST /api/users/password", s.handleUserPassword)

	// 老师自己的房间
	mux.HandleFunc("GET /api/board", s.handleBoard)
	mux.HandleFunc("GET /api/export.csv", s.handleExport)
	mux.HandleFunc("POST /api/reset", s.handleReset)
	mux.HandleFunc("POST /api/settings", s.handleSettings)

	return securityHeaders(s.withCORS(mux))
}

// securityHeaders 统一挂几个基础安全头。
// API 只回 JSON，主要作用是禁止内容嗅探、禁止被 iframe 嵌套。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

/* ---------------------------------------------------------------- 跨域 */

// withCORS 处理跨域：前端在 EdgeOne，后端在另一台服务器，属于跨域请求。
// 鉴权走 Authorization 请求头而不是 Cookie，所以默认允许 *。
func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && s.originAllowed(origin) {
			if s.corsAll || origin == "null" {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.Header().Set("Access-Control-Max-Age", "86400")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) originAllowed(origin string) bool {
	if s.corsAll || origin == "null" {
		return true
	}
	o := strings.ToLower(strings.TrimRight(origin, "/"))
	for _, v := range s.corsList {
		if v == o {
			return true
		}
	}
	return false
}

func parseOrigins(v string) (list []string, all bool) {
	v = strings.TrimSpace(v)
	if v == "" || v == "*" {
		return nil, true
	}
	for _, p := range strings.Split(v, ",") {
		p = strings.ToLower(strings.TrimRight(strings.TrimSpace(p), "/"))
		if p != "" {
			list = append(list, p)
		}
	}
	if len(list) == 0 {
		return nil, true
	}
	return list, false
}

/* ---------------------------------------------------------------- 鉴权辅助 */

func (s *Server) bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (s *Server) authUser(r *http.Request) (string, User, bool) {
	tok := s.bearerToken(r)
	if tok == "" {
		return "", User{}, false
	}
	name, ok := s.sessions.lookup(tok)
	if !ok {
		return "", User{}, false
	}
	u, ok := s.store.User(name)
	if !ok {
		return "", User{}, false
	}
	return name, u, true
}

func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) (string, User, bool) {
	name, u, ok := s.authUser(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "请先登录")
		return "", User{}, false
	}
	return name, u, true
}

// requireManager 要求 owner 或 admin。
func (s *Server) requireManager(w http.ResponseWriter, r *http.Request) (string, User, bool) {
	name, u, ok := s.requireUser(w, r)
	if !ok {
		return "", User{}, false
	}
	if roleRank(u.Role) < roleRank(RoleAdmin) {
		writeErr(w, http.StatusForbidden, "forbidden", "需要管理员权限")
		return "", User{}, false
	}
	return name, u, true
}

// canManage 判断 caller 能不能改密码 / 删除 target。
// 自己改自己走 /api/auth/password，这里一律拒绝。
func canManage(caller, target User) bool {
	if caller.Username == target.Username {
		return false
	}
	switch caller.Role {
	case RoleOwner:
		return target.Role != RoleOwner
	case RoleAdmin:
		return target.Role == RoleUser
	}
	return false
}

// canCreateRole：owner 能建 admin/user，admin 只能建 user，owner 本身不新建。
func canCreateRole(caller User, role string) bool {
	switch caller.Role {
	case RoleOwner:
		return role == RoleAdmin || role == RoleUser
	case RoleAdmin:
		return role == RoleUser
	}
	return false
}

/* ---------------------------------------------------------------- 账号接口 */

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	name := strings.TrimSpace(req.Username)
	if name == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "请填写用户名和密码")
		return
	}
	// 超长口令直接拒，避免拿它去跑 PBKDF2
	if len(req.Password) > 128 {
		writeErr(w, http.StatusBadRequest, "bad_request", "密码过长")
		return
	}

	key := strings.ToLower(name)
	if ok, wait := s.limiter.allowed(key); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeErr(w, http.StatusTooManyRequests, "rate_limited",
			fmt.Sprintf("密码错误次数过多，请 %d 秒后再试", wait))
		return
	}

	u, ok := s.store.User(name)
	if !ok || !verifyPassword(u.Pass, req.Password) {
		s.limiter.fail(key)
		writeErr(w, http.StatusUnauthorized, "bad_credentials", "用户名或密码不对")
		return
	}
	s.limiter.reset(key)

	tok := s.sessions.create(name)
	log.Printf("登录 %s", name)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "token": tok, "username": name,
		"role": u.Role, "default_pass": u.DefaultPass,
	})
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	name, u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "username": name, "role": u.Role, "default_pass": u.DefaultPass,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if tok := s.bearerToken(r); tok != "" {
		s.sessions.drop(tok)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAuthPassword(w http.ResponseWriter, r *http.Request) {
	name, u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	if !verifyPassword(u.Pass, req.OldPassword) {
		writeErr(w, http.StatusUnauthorized, "bad_credentials", "原密码不对")
		return
	}
	if !validPassword(req.NewPassword) {
		writeErr(w, http.StatusBadRequest, "bad_request", "新密码至少 8 位")
		return
	}
	enc, err := hashPassword(req.NewPassword)
	if err != nil {
		log.Printf("口令哈希失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "修改失败，请稍后再试")
		return
	}
	if err := s.store.SetPassword(name, enc, false); err != nil {
		log.Printf("改密码落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	// 改完密码把这个人所有旧会话踢掉，再给当前页面发一张新的，
	// 别的设备上的登录会立刻失效，当前这台不掉线。
	s.sessions.dropUser(name)
	tok := s.sessions.create(name)
	log.Printf("修改密码 %s", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": tok})
}

/* ---------------------------------------------------------------- 用户管理 */

func (s *Server) handleUserList(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireManager(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "users": s.store.ListUsers()})
}

func (s *Server) handleUserCreate(w http.ResponseWriter, r *http.Request) {
	_, caller, ok := s.requireManager(w, r)
	if !ok {
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Role     string `json:"role"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	name := strings.TrimSpace(req.Username)
	if !validUsername(name) {
		writeErr(w, http.StatusBadRequest, "bad_request", "用户名只能是中英文、数字、下划线或连字符，2–20 个字符")
		return
	}
	if !validPassword(req.Password) {
		writeErr(w, http.StatusBadRequest, "bad_request", "密码至少 8 位")
		return
	}
	role := strings.ToLower(strings.TrimSpace(req.Role))
	if role == "" {
		role = RoleUser
	}
	if role == RoleOwner {
		writeErr(w, http.StatusBadRequest, "bad_request", "owner 只能有一个，不能新建")
		return
	}
	if !canCreateRole(caller, role) {
		writeErr(w, http.StatusForbidden, "forbidden", "你没有创建这种角色的权限")
		return
	}
	enc, err := hashPassword(req.Password)
	if err != nil {
		log.Printf("口令哈希失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "创建失败，请稍后再试")
		return
	}
	if err := s.store.CreateUser(name, enc, role); err != nil {
		if errors.Is(err, ErrUserExists) {
			writeErr(w, http.StatusConflict, "conflict", "用户名已存在")
			return
		}
		log.Printf("建用户落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	log.Printf("新建用户 %s（%s）", name, role)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": name, "role": role})
}

func (s *Server) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	caller, cuser, ok := s.requireManager(w, r)
	if !ok {
		return
	}
	var req struct {
		Username string `json:"username"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	name := strings.TrimSpace(req.Username)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少用户名")
		return
	}
	if name == caller {
		writeErr(w, http.StatusBadRequest, "cannot_delete_self", "不能删除自己")
		return
	}
	target, exists := s.store.User(name)
	if !exists {
		writeErr(w, http.StatusNotFound, "not_found", "用户不存在")
		return
	}
	if target.Role == RoleOwner {
		writeErr(w, http.StatusBadRequest, "cannot_delete_owner", "owner 账号不允许删除")
		return
	}
	if !canManage(cuser, target) {
		writeErr(w, http.StatusForbidden, "forbidden", "admin 只能删除普通老师")
		return
	}
	if err := s.store.DeleteUser(name); err != nil {
		log.Printf("删用户落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	s.sessions.dropUser(name)
	log.Printf("%s 删除了用户 %s", caller, name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleUserPassword 是管理员给人重置密码，不需要原密码。
// 目标账号的所有登录会被踢掉，让他用新密码重新登录。
func (s *Server) handleUserPassword(w http.ResponseWriter, r *http.Request) {
	caller, cuser, ok := s.requireManager(w, r)
	if !ok {
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	name := strings.TrimSpace(req.Username)
	if name == caller {
		writeErr(w, http.StatusBadRequest, "use_self_service", "改自己的密码请用右上角「改密码」")
		return
	}
	target, exists := s.store.User(name)
	if !exists {
		writeErr(w, http.StatusNotFound, "not_found", "用户不存在")
		return
	}
	if !canManage(cuser, target) {
		writeErr(w, http.StatusForbidden, "forbidden", "你没有修改这个账号密码的权限")
		return
	}
	if !validPassword(req.Password) {
		writeErr(w, http.StatusBadRequest, "bad_request", "密码至少 8 位")
		return
	}
	enc, err := hashPassword(req.Password)
	if err != nil {
		log.Printf("口令哈希失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "修改失败，请稍后再试")
		return
	}
	if err := s.store.SetPassword(name, enc, false); err != nil {
		log.Printf("重置密码落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	s.sessions.dropUser(name)
	log.Printf("%s 重置了 %s 的密码", caller, name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

/* ---------------------------------------------------------------- 老师房间 */

func (s *Server) handleBoard(w http.ResponseWriter, r *http.Request) {
	name, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.store.Board(name))
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	name, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	data := s.store.CSV(name)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="bore_gauge_scores.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	name, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	if err := s.store.Reset(name); err != nil {
		log.Printf("清空数据落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	log.Printf("%s 清空了本堂课数据", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSettings 保存本堂课的课堂设置，目前只有读数练习的每轮题量。
// read_target = 0 表示不限题数自由练习。
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	name, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		ReadTarget *int `json:"read_target"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	if req.ReadTarget == nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少 read_target")
		return
	}
	if err := s.store.SetReadTarget(name, *req.ReadTarget); err != nil {
		switch {
		case errors.Is(err, ErrBadReadTarget):
			writeErr(w, http.StatusBadRequest, "bad_request",
				fmt.Sprintf("题量只能是 0（不限）到 %d 之间的整数", readTargetMax))
		case errors.Is(err, ErrUnknownTeacher):
			writeErr(w, http.StatusNotFound, "unknown_teacher", "账号不存在")
		default:
			log.Printf("保存课堂设置落盘失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		}
		return
	}
	log.Printf("%s 把本轮读数题量设成 %d", name, *req.ReadTarget)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "read_target": *req.ReadTarget})
}

/* ---------------------------------------------------------------- 学生端 */

func (s *Server) handleStudentLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Teacher string `json:"teacher"`
		Class   string `json:"cls"`
		No      string `json:"no"`
		Name    string `json:"name"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	teacher := strings.TrimSpace(req.Teacher)
	if teacher == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少班级标识，请重新扫码")
		return
	}
	name := clip(req.Name, 32)
	class := clip(req.Class, 32)
	no := clip(req.No, 16)
	if name == "" || class == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "请填写班级和姓名")
		return
	}

	sid, isNew, err := s.store.Login(teacher, class, no, name)
	if err != nil {
		if errors.Is(err, ErrUnknownTeacher) {
			writeErr(w, http.StatusNotFound, "unknown_teacher", "二维码已失效，请重新扫描老师提供的二维码")
			return
		}
		log.Printf("签到落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	if isNew {
		log.Printf("签到 %s / %s %s -> %s", teacher, class, name, sid)
	}
	// read_target 让刚进课堂的学生立刻按老师设置的题量走。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "sid": sid, "name": name, "cls": class, "no": no, "teacher": teacher,
		"is_new": isNew, "read_target": s.store.ReadTarget(teacher),
	})
}

func (s *Server) handleStudentReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Teacher   string         `json:"teacher"`
		SID       string         `json:"sid"`
		Progress  *Progress      `json:"progress"`
		PreAnswer string         `json:"pre_answer"`
		Read      *ReadStats     `json:"read"`
		Reasons   map[string]int `json:"reasons"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	teacher := strings.TrimSpace(req.Teacher)
	if teacher == "" || req.SID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少班级标识或 sid")
		return
	}
	preAnswer := clip(req.PreAnswer, 200)

	if _, err := s.store.Report(teacher, req.SID, req.Progress, req.Read, req.Reasons, preAnswer); err != nil {
		switch {
		case errors.Is(err, ErrUnknownTeacher):
			writeErr(w, http.StatusNotFound, "unknown_teacher", "二维码已失效，请重新扫描老师提供的二维码")
		case errors.Is(err, ErrUnknownSID):
			writeErr(w, http.StatusNotFound, "unknown_sid", "本堂课没有你的签到记录，请重新签到")
		default:
			log.Printf("上报落盘失败: %v", err)
			writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		}
		return
	}
	// 顺带回传当前题量：老师中途改了设置，学生端下一次上报（含每分钟心跳）就能跟上。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "read_target": s.store.ReadTarget(teacher),
	})
}

/* ---------------------------------------------------------------- 评价（按人） */

func (s *Server) handleEvalRubric(w http.ResponseWriter, r *http.Request) {
	rub := evalRubric()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "weights": rub.Weights, "items": rub.Items,
	})
}

func (s *Server) handleEvalState(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Teacher string `json:"teacher"`
		SID     string `json:"sid"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	teacher := strings.TrimSpace(req.Teacher)
	sid := strings.TrimSpace(req.SID)
	if teacher == "" || sid == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少班级标识或 sid")
		return
	}
	state, err := s.store.EvalState(teacher, sid)
	if err != nil {
		writeEvalStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "rubric": evalRubric(),
		"me": state.Me, "self_scores": state.SelfScores,
		"received_peer_count": state.ReceivedPeerCount,
		"teacher_done":        state.TeacherDone,
		"peers":               state.Peers, "result": state.Result,
	})
}

func (s *Server) handleEvalSelf(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Teacher string `json:"teacher"`
		SID     string `json:"sid"`
		Scores  []int  `json:"scores"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	teacher := strings.TrimSpace(req.Teacher)
	sid := strings.TrimSpace(req.SID)
	if teacher == "" || sid == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少班级标识或 sid")
		return
	}
	if err := s.store.SetSelfEval(teacher, sid, req.Scores); err != nil {
		writeEvalStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleEvalPeer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Teacher   string `json:"teacher"`
		SID       string `json:"sid"`
		TargetEID string `json:"target_eid"`
		Scores    []int  `json:"scores"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	teacher := strings.TrimSpace(req.Teacher)
	sid := strings.TrimSpace(req.SID)
	target := strings.TrimSpace(req.TargetEID)
	if teacher == "" || sid == "" || target == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少班级标识、sid 或 target_eid")
		return
	}
	if err := s.store.SetPeerEval(teacher, sid, target, req.Scores); err != nil {
		writeEvalStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleEvalTeacher(w http.ResponseWriter, r *http.Request) {
	name, _, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		TargetEID string `json:"target_eid"`
		Scores    []int  `json:"scores"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	target := strings.TrimSpace(req.TargetEID)
	if target == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少 target_eid")
		return
	}
	if err := s.store.SetTeacherEval(name, target, req.Scores); err != nil {
		writeEvalStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writeEvalStoreError 把评价 Store 错误统一映射成 API 错误码。
func writeEvalStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUnknownTeacher):
		writeErr(w, http.StatusNotFound, "unknown_teacher", "二维码已失效，请重新扫描老师提供的二维码")
	case errors.Is(err, ErrUnknownSID):
		writeErr(w, http.StatusNotFound, "unknown_sid", "本堂课没有你的签到记录，请重新签到")
	case errors.Is(err, ErrUnknownEvalTarget):
		writeErr(w, http.StatusNotFound, "unknown_target", "没有找到这位学生，请刷新页面后重试")
	case errors.Is(err, ErrBadEvalTarget):
		writeErr(w, http.StatusBadRequest, "bad_eval_target", "只能给同班的其他同学写互评")
	case errors.Is(err, ErrBadEvalScores):
		writeErr(w, http.StatusBadRequest, "bad_eval_scores", "评分必须是 5 个 0 到对应配分的整数")
	default:
		log.Printf("评价保存失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
	}
}

/* ---------------------------------------------------------------- 基础 */

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"service": "bore-gauge-class",
		"msg":     "这是 API 服务，页面在前端静态托管（frontend/）。",
		"ts":      nowMS(),
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ts": nowMS()})
}

// decodeJSON 限制请求体大小，避免一个坏请求吃掉内存。
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	return json.NewDecoder(r.Body).Decode(v)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, kind, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": kind, "msg": msg})
}

// clip 去掉首尾空白、清掉控制字符（防日志和 CSV 被换行污染），再按字符截断。
func clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return strings.TrimSpace(string(r))
}

const tokenAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// randToken 生成学生 sid，排除易混淆的 0/O/1/I。
func randToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	out := make([]byte, n)
	for i, b := range buf {
		out[i] = tokenAlphabet[int(b)%len(tokenAlphabet)]
	}
	return string(out)
}
