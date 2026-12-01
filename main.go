package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	defaultAdminUser = "admin"
	defaultAdminPass = "Luyichen2009@!@!"
)

func main() {
	log.SetFlags(log.Ltime)
	log.SetPrefix("[课堂] ")

	var (
		addr = flag.String("addr", env("ADDR", ":8000"), "监听地址，例如 :8000")
		data = flag.String("data", env("DATA_FILE", "data.json"), "数据文件路径")
	)
	flag.Parse()

	if strings.TrimSpace(os.Getenv("CLASS_TOKEN")) != "" {
		log.Print("提示：CLASS_TOKEN 已废弃（改用账号登录），该配置会被忽略")
	}

	store, err := NewStore(*data)
	if err != nil {
		log.Fatalf("读取数据文件失败: %v", err)
	}
	// 落盘是异步合并的，退出前必须收尾，否则最后几百毫秒的数据会丢。
	defer store.Close()

	adminUser := env("ADMIN_USER", defaultAdminUser)
	adminPass := env("ADMIN_PASSWORD", defaultAdminPass)
	enc, err := hashPassword(adminPass)
	if err != nil {
		log.Fatalf("初始化管理员失败: %v", err)
	}
	created, err := store.SeedAdmin(adminUser, enc)
	if err != nil {
		log.Fatalf("写入初始管理员失败: %v", err)
	}
	if created {
		log.Printf("已创建初始管理员 %q（默认密码），登录后请尽快修改", adminUser)
	}

	srv := newServer(store)
	srv.corsList, srv.corsAll = parseOrigins(os.Getenv("CORS_ORIGINS"))

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	banner(*addr, *data, os.Getenv("CORS_ORIGINS"), adminUser)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		log.Fatalf("启动失败: %v", err)
	case <-ctx.Done():
		log.Print("收到停止信号，正在退出…")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("退出时仍有请求未完成: %v", err)
		}
		// 停掉后台刷新协程并做最后一次落盘，相当于优雅 Flush。
		store.Close()
	}
	log.Print("已停止")
}

func banner(addr, data, cors, adminUser string) {
	host := "http://<服务器地址>" + addr
	if !strings.HasPrefix(addr, ":") {
		host = "http://" + addr
	}
	corsDesc := cors
	if corsDesc == "" || corsDesc == "*" {
		corsDesc = "*（允许任意来源；鉴权走 Authorization 头，不靠 Cookie）"
	}

	log.Printf("内径百分表实训 · 课堂 API")
	log.Printf("监听地址   %s", addr)
	log.Printf("数据文件   %s", data)
	log.Printf("访问地址   %s", host)
	log.Printf("CORS       %s", corsDesc)
	log.Printf("账号体系   管理员 %q；每个老师账号有自己的房间和学生入口", adminUser)
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
