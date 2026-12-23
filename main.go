package main

import (
	"embed"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"PoliceStyleWorkspace/handlers"
	"PoliceStyleWorkspace/middleware"
	"PoliceStyleWorkspace/models"
	"golang.org/x/sys/windows"
)

//go:embed static
var embeddedStatic embed.FS

//go:embed loginpage/login.html
var loginPageTemplate string

// buildLoginPage 把登录页里的 __MAIN_CSS__ 换成当前构建产物的样式表路径。
// 登录页只引用样式（不含业务脚本），所以样式表本身不需要鉴权。
func buildLoginPage(staticFS fs.FS) []byte {
	css := ""
	if entries, err := fs.Glob(staticFS, "assets/main-*.css"); err == nil && len(entries) > 0 {
		css = "/" + entries[0]
	}
	return []byte(strings.ReplaceAll(loginPageTemplate, "__MAIN_CSS__", css))
}

// isLoggedIn 只读会话、不刷新空闲计时，供静态资源鉴权使用。
func isLoggedIn(app *handlers.App, r *http.Request) bool {
	if app == nil || app.Sessions == nil {
		return false
	}
	_, ok := app.Sessions.GetPassive(r)
	return ok
}

// requireLogin 包住业务页面与静态资源：未登录直接跳登录页。
func requireLogin(app *handlers.App, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isLoggedIn(app, r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		next(w, r)
	}
}

// sessionIdleTimeout is how long a session survives without user activity. It is
// an idle window, not a fixed lifetime: every request that counts as activity
// (and the frontend's explicit heartbeat) pushes the deadline forward.
const sessionIdleTimeout = 10 * time.Minute

func main() {
	instance, firstInstance := acquireServerInstance()
	if !firstInstance {
		return
	}
	defer windows.CloseHandle(instance)

	port := flag.Int("port", 3456, "HTTP service port")
	flag.Parse()

	baseDir := runtimeRoot()
	mustMkdir(filepath.Join(baseDir, "databases"))
	mustMkdir(filepath.Join(baseDir, "log"))
	mustMkdir(filepath.Join(baseDir, "config"))

	logFile, err := openRollingLog(filepath.Join(baseDir, "log", "server.log"))
	if err != nil {
		panic(err)
	}
	defer logFile.Close()
	// The audit file is independent from the live local terminal pipe. This
	// keeps GUI display real-time while preserving the log for later review.
	terminal := newTerminalBroadcaster()
	log.SetOutput(io.MultiWriter(logFile, terminal, os.Stdout))
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	db, initialPassword, err := models.Init(filepath.Join(baseDir, "databases", "police_style.db"))
	if err != nil {
		log.Fatalf("database init failed: %v", err)
	}
	defer db.Close()
	if initialPassword != "" {
		log.Printf("[系统] 初始密码: %s", initialPassword)
	}

	sessionStore := middleware.NewSessionStore(sessionIdleTimeout)
	app := handlers.NewApp(db, sessionStore, filepath.Join(baseDir, "log", "server.log"), filepath.Join(baseDir, "config"))
	app.StartDailyReportScheduler()
	app.StartReportEventScheduler()

	staticFS, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		log.Fatalf("static fs init failed: %v", err)
	}

	mux := http.NewServeMux()
	// 业务页面统一走 requireLogin：未登录一律跳回登录页，避免未登录就把
	// 前端 bundle（含全部接口路径与业务规则）下载走。
	for route, page := range map[string]string{
		"/students":         "students.html",
		"/deductions":       "deductions.html",
		"/multi-deductions": "multi-deductions.html",
		"/semester":         "semester.html",
		"/dorms":            "dorms.html",
		"/daily-management": "daily-management.html",
		"/monthly-export":   "monthly-export.html",
		"/daily-report":     "workspace.html",
		"/report-events":    "report-events.html",
	} {
		mux.HandleFunc("GET "+route, requireLogin(app, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, staticFS, page)
		}))
	}
	mux.HandleFunc("/", spaHandler(staticFS, func(r *http.Request) bool { return isLoggedIn(app, r) }, buildLoginPage(staticFS)))
	mux.HandleFunc("POST /api/login", app.Login)
	mux.Handle("POST /api/change-password", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ChangePassword)))
	mux.Handle("GET /api/check-auth", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.CheckAuth)))
	// 时钟对时是后台轮询，不刷新会话：闲置页面到点仍会掉线。
	mux.Handle("GET /api/clock", middleware.RequireAuthPassive(sessionStore, http.HandlerFunc(app.ServerClock)))
	mux.Handle("POST /api/session/touch", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.TouchSession)))
	mux.Handle("GET /api/workspace/stats", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.WorkspaceStats)))
	mux.Handle("GET /api/workspace/out-of-semester-records", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListOutOfSemesterRecords)))
	mux.Handle("GET /api/workspace/multi-without-subrecords-records", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListMultiWithoutSubrecordsWorkspaceRecords)))
	mux.Handle("GET /api/workspace/unassigned-records", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListUnassignedWorkspaceRecords)))
	mux.Handle("GET /api/workspace/punishment-list/{name}/weeks/{week}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.PunishmentList)))
	mux.Handle("GET /api/daily-management/{name}/weeks/{week}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DailyManagementWeek)))
	mux.Handle("GET /api/daily-management/{name}/weeks", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DailyManagementWeeks)))
	mux.Handle("GET /api/daily-management/photos-export", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ExportDailyPhotos)))
	mux.Handle("POST /api/appeal/export-job", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.StartAppealExportJob)))
	mux.Handle("GET /api/appeal/export-job/{job}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.AppealExportJobStatus)))
	mux.Handle("GET /api/appeal/export-job/{job}/download", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.AppealExportJobDownload)))
	mux.Handle("GET /api/weekly-setting", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.WeeklySetting)))
	mux.Handle("PUT /api/weekly-setting", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.SaveWeeklySetting)))
	mux.Handle("GET /api/daily-management/{name}/summary", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DailyManagementSummary)))
	mux.Handle("GET /api/daily-management/{name}/weeks/{week}/export", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ExportDailyManagementWeek)))
	mux.Handle("GET /api/daily-management/{name}/weeks/{week}/export-preferences", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.GetDailyExportPreferences)))
	mux.Handle("POST /api/daily-management/{name}/weeks/{week}/export-preferences", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.SaveDailyExportPreferences)))
	mux.Handle("GET /api/daily-management/{name}/weeks/{week}/records", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DailyManagementWeekRecords)))

	mux.Handle("GET /api/appeal/config", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.GetAppealConfig)))
	mux.Handle("POST /api/appeal/config", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.SaveAppealConfig)))
	mux.Handle("POST /api/appeal/upload-photo", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UploadAppealPhoto)))
	mux.Handle("GET /api/appeal/photo", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.AppealPhoto)))
	mux.Handle("POST /api/appeal/delete-photo", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteAppealPhoto)))
	mux.Handle("GET /api/appeal/export-zip", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ExportAppealZip)))
	mux.Handle("POST /api/appeal/batch-export", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.BatchExportAppealZip)))
	mux.Handle("GET /api/daily-management/{name}/summary/export", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ExportDailyManagementSummary)))
	mux.Handle("GET /api/monthly-summary/export", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ExportMonthlySummary)))
	mux.Handle("GET /api/daily-report/config", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.GetDailyReportConfig)))
	mux.Handle("PUT /api/daily-report/config", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.SaveDailyReportConfig)))
	mux.Handle("GET /api/daily-report/robots", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListDingTalkRobots)))
	mux.Handle("POST /api/daily-report/robots", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.SaveDingTalkRobot)))
	mux.Handle("DELETE /api/daily-report/robots", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteDingTalkRobot)))
	mux.Handle("GET /api/daily-report/logs", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListDailyReportLogs)))
	mux.Handle("DELETE /api/daily-report/logs", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteDailyReportLog)))
	mux.Handle("DELETE /api/daily-report/logs/all", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ClearDailyReportLogs)))
	mux.Handle("GET /api/daily-report/logs/export", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ExportDailyReportLog)))
	mux.Handle("POST /api/daily-report/run", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.RunDailyReportNow)))
	mux.Handle("GET /api/report-events", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListReportEvents)))
	mux.Handle("POST /api/report-events", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.CreateReportEvent)))
	mux.Handle("PUT /api/report-events/{id}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UpdateReportEvent)))
	mux.Handle("DELETE /api/report-events/{id}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteReportEvent)))
	mux.Handle("POST /api/report-events/{id}/test", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.TestReportEvent)))
	mux.Handle("POST /api/logout", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.Logout)))
	mux.Handle("GET /api/squad", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.GetSquad)))
	mux.Handle("PUT /api/squad", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UpdateSquad)))
	mux.Handle("GET /api/semesters", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListSemesters)))
	mux.Handle("POST /api/semesters", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.CreateSemester)))
	mux.Handle("GET /api/semesters/{name}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.GetSemester)))
	mux.Handle("PUT /api/semesters/{name}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UpdateSemester)))
	mux.Handle("DELETE /api/semesters/{name}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteSemester)))
	mux.Handle("GET /api/dorms", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListDorms)))
	mux.Handle("POST /api/dorms", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.CreateDorm)))
	mux.Handle("PUT /api/dorms/{name}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UpdateDorm)))
	mux.Handle("DELETE /api/dorms/{name}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteDorm)))
	mux.Handle("PUT /api/dorms/reorder", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ReorderDorms)))
	mux.Handle("GET /api/students", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListStudents)))
	mux.Handle("POST /api/students", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.CreateStudent)))
	mux.Handle("PUT /api/students/{id}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UpdateStudent)))
	mux.Handle("DELETE /api/students/{id}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteStudent)))
	mux.Handle("POST /api/students/batch-delete", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.BatchDeleteStudents)))
	mux.Handle("POST /api/students/import", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ImportStudents)))
	mux.Handle("GET /api/students/template", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DownloadStudentTemplate)))
	mux.Handle("GET /api/deductions", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListDeductionRecords)))
	mux.Handle("POST /api/deductions", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.CreateDeductionRecord)))
	mux.Handle("PUT /api/deductions/{id}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UpdateDeductionRecord)))
	mux.Handle("PUT /api/deductions/{id}/recognition", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UpdateDeductionRecognition)))
	mux.Handle("DELETE /api/deductions/{id}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteDeductionRecord)))
	mux.Handle("POST /api/deductions/batch-delete", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.BatchDeleteDeductionRecords)))
	mux.Handle("POST /api/deductions/import", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ImportDeductionRecords)))
	mux.Handle("GET /api/deductions/template", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DownloadDeductionTemplate)))
	mux.Handle("GET /api/multi-deductions", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListMultiDeductions)))
	mux.Handle("POST /api/multi-deductions", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.CreateMultiDeduction)))
	mux.Handle("PUT /api/multi-deductions/{id}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.UpdateMultiDeduction)))
	mux.Handle("POST /api/multi-deductions/batch-delete", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteMultiDeductions)))
	mux.Handle("POST /api/multi-deductions/import", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ImportMultiDeductions)))
	mux.Handle("GET /api/multi-deductions/template", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DownloadMultiDeductionTemplate)))
	mux.Handle("GET /api/multi-deductions/{id}/subrecords", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.ListMultiDeductionSubrecords)))
	mux.Handle("PUT /api/multi-deductions/{id}/subrecords", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.SaveMultiDeductionSubrecord)))
	mux.Handle("DELETE /api/multi-deductions/{id}/subrecords/{subID}", middleware.RequireAuth(sessionStore, http.HandlerFunc(app.DeleteMultiDeductionSubrecord)))

	server := &http.Server{
		Addr:              fmt.Sprintf("127.0.0.1:%d", *port),
		Handler:           loggingMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	app.SetServer(server)
	apiStop := make(chan struct{})
	var stopOnce sync.Once
	app.SetStopFunc(func() { stopOnce.Do(func() { close(apiStop) }) })

	go func() {
		log.Printf("[系统] 纪检工作台服务启动，监听地址: 127.0.0.1:%d", *port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server failed: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case <-stop:
	case <-apiStop:
	}
	log.Println("[系统] 收到退出信号，服务关闭")
}

func executableDir() string {
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	return filepath.Dir(exe)
}

// Release executables live in bin/, while mutable data belongs to the sibling
// databases/, config/, and log/ directories specified by the release layout.
func runtimeRoot() string {
	dir := executableDir()
	if strings.EqualFold(filepath.Base(dir), "bin") {
		return filepath.Dir(dir)
	}
	return dir
}

func mustMkdir(path string) {
	if err := os.MkdirAll(path, 0755); err != nil {
		panic(err)
	}
}

type rollingLog struct {
	mu        sync.Mutex
	path      string
	maxSize   int64
	file      *os.File
	size      int64
	pending   []byte
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func openRollingLog(path string) (*rollingLog, error) {
	writer := &rollingLog{
		path: path, maxSize: 10 * 1024 * 1024,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	if err := writer.open(); err != nil {
		return nil, err
	}
	go writer.flushLoop()
	return writer, nil
}

func (w *rollingLog) open() error {
	file, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	w.file, w.size = file, info.Size()
	return nil
}

func (w *rollingLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.size+int64(len(w.pending))+int64(len(p)) > w.maxSize {
		if err := w.flushLocked(); err != nil {
			return 0, err
		}
		if err := w.rotate(); err != nil {
			return 0, err
		}
	}
	w.pending = append(w.pending, p...)
	return len(p), nil
}

func (w *rollingLog) flushLoop() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	defer close(w.done)
	for {
		select {
		case <-ticker.C:
			w.mu.Lock()
			_ = w.flushLocked()
			w.mu.Unlock()
		case <-w.stop:
			return
		}
	}
}

func (w *rollingLog) flushLocked() error {
	if len(w.pending) == 0 {
		return nil
	}
	n, err := w.file.Write(w.pending)
	w.size += int64(n)
	w.pending = w.pending[n:]
	return err
}

func (w *rollingLog) rotate() error {
	if err := w.file.Close(); err != nil {
		return err
	}
	backup := w.path + "." + time.Now().Format("20060102150405")
	if err := os.Rename(w.path, backup); err != nil && !os.IsNotExist(err) {
		return err
	}
	return w.open()
}

func (w *rollingLog) Close() error {
	w.closeOnce.Do(func() { close(w.stop) })
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	flushErr := w.flushLocked()
	closeErr := w.file.Close()
	w.file = nil
	if flushErr != nil {
		return flushErr
	}
	return closeErr
}

func spaHandler(staticFS fs.FS, authed func(*http.Request) bool, loginPage []byte) http.HandlerFunc {
	fileServer := http.FileServer(http.FS(staticFS))
	serveLogin := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(loginPage)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		// 登录页本身必须公开；未登录访问其它任何页面/资源都跳回登录页，
		// 这样前端 bundle 不会在未登录状态下被下载。
		// /login 始终提供登录页：CSRF 过期时前端会跳到 /login 让用户重新登录，
		// 若这里把已登录用户弹回 /workspace，就会来回跳、退不出去。
		if path == "/login" {
			serveLogin(w, r)
			return
		}
		if path == "/" {
			if authed(r) {
				http.Redirect(w, r, "/workspace", http.StatusFound)
				return
			}
			serveLogin(w, r)
			return
		}
		// 图标与样式表不属于业务内容，放行（登录页要用它们还原原样式）
		if path == "/favicon.ico" || path == "/icon.png" || strings.HasSuffix(path, ".css") {
			fileServer.ServeHTTP(w, r)
			return
		}
		if !authed(r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if path == "/change-password" {
			http.ServeFileFS(w, r, staticFS, "change-password.html")
			return
		}
		if path == "/workspace" {
			http.ServeFileFS(w, r, staticFS, "workspace.html")
			return
		}
		if path == "/semester" {
			http.ServeFileFS(w, r, staticFS, "semester.html")
			return
		}
		if path == "/dorms" {
			http.ServeFileFS(w, r, staticFS, "dorms.html")
			return
		}
		if path == "/daily-management" {
			http.ServeFileFS(w, r, staticFS, "daily-management.html")
			return
		}
		if path == "/monthly-export" {
			http.ServeFileFS(w, r, staticFS, "monthly-export.html")
			return
		}
		if path == "/report-events" {
			http.ServeFileFS(w, r, staticFS, "report-events.html")
			return
		}
		if path == "/favicon.ico" {
			http.ServeFileFS(w, r, staticFS, "favicon.ico")
			return
		}
		fileServer.ServeHTTP(w, r)
	}
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("[访问] %s %s %s", r.Method, r.URL.Path, time.Since(start))
	})
}
