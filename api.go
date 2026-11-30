package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strings"
)

const maxBodyBytes = 64 << 10

// Server 承载路由、鉴权与内置静态资源。
type Server struct {
	store      *Store
	token      string // 课堂口令：教师端接口需要，学生端不需要
	publicBase string // 可选，显式配置的公网地址；为空表示用浏览器地址
	web        fs.FS
	static     fs.FS
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /", s.handlePage)
	mux.Handle("GET /static/", http.StripPrefix("/static/", s.staticHandler()))

	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/ping", s.handlePing)

	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/report", s.handleReport)

	mux.HandleFunc("GET /api/board", s.handleBoard)
	mux.HandleFunc("GET /api/export.csv", s.handleExport)
	mux.HandleFunc("POST /api/reset", s.handleReset)

	return mux
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/", "/teacher", "/teacher.html":
		s.serveFile(w, "teacher.html")
	case "/student", "/student.html":
		s.serveFile(w, "student.html")
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) serveFile(w http.ResponseWriter, name string) {
	buf, err := fs.ReadFile(s.web, name)
	if err != nil {
		http.Error(w, "template missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf)
}

func (s *Server) staticHandler() http.Handler {
	fileServer := http.FileServerFS(s.static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ts": nowMS()})
}

// isTeacher 校验课堂口令，支持请求头或 ?k= 查询参数（导出 CSV 走浏览器下载，带不了请求头）。
func (s *Server) isTeacher(r *http.Request) bool {
	got := r.Header.Get("X-Class-Token")
	if got == "" {
		got = r.URL.Query().Get("k")
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func (s *Server) handleBoard(w http.ResponseWriter, r *http.Request) {
	if !s.isTeacher(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "需要课堂口令：请用启动终端里打印的教师端地址打开")
		return
	}
	writeJSON(w, http.StatusOK, s.store.Board(s.publicBase))
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if !s.isTeacher(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "需要课堂口令")
		return
	}
	data := s.store.CSV()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="bore_gauge_scores.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	if !s.isTeacher(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "需要课堂口令")
		return
	}
	if err := s.store.Reset(); err != nil {
		log.Printf("清空数据落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	log.Printf("已清空本堂课数据")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		Class string `json:"cls"`
		No    string `json:"no"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	name := clip(req.Name, 32)
	class := clip(req.Class, 32)
	no := clip(req.No, 16)
	if name == "" || class == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "请填写班级和姓名")
		return
	}

	sid, isNew, err := s.store.Login(class, no, name)
	if err != nil {
		log.Printf("签到落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	if isNew {
		log.Printf("签到 %s %s -> %s", class, name, sid)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "sid": sid, "name": name, "cls": class, "no": no, "is_new": isNew,
	})
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SID      string         `json:"sid"`
		Progress *Progress      `json:"progress"`
		Read     *ReadStats     `json:"read"`
		Reasons  map[string]int `json:"reasons"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	if req.SID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少 sid")
		return
	}

	if _, err := s.store.Report(req.SID, req.Progress, req.Read, req.Reasons); err != nil {
		if errors.Is(err, ErrUnknownSID) {
			writeErr(w, http.StatusNotFound, "unknown_sid", "本堂课没有你的签到记录，请重新签到")
			return
		}
		log.Printf("上报落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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

// clip 去掉首尾空白并按字符截断，防止有人提交超长姓名把看板撑坏。
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return strings.TrimSpace(string(r))
}

const tokenAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// randToken 生成课堂口令 / 学生 sid，排除易混淆的 0/O/1/I。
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
