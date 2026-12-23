package handlers

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"PoliceStyleWorkspace/models"

	_ "embed"
)

//go:embed embedded/squad_appeal_template.doc
var squadAppealTemplate []byte

//go:embed embedded/school_appeal_template.doc
var schoolAppealTemplate []byte

// appealRecord is per-template data stored in JSON under "templates"
type appealRecord struct {
	TextContent string `json:"text_content"`
	// DdPhotos 是「扣分照片」；ScreenPhotos 是「扣分项目截图」。
	// 校督模板里这两类照片都插到同一个位置 <photo1>。
	DdPhotos     []string `json:"dd_photos,omitempty"`
	ScreenPhotos []string `json:"screen_photos,omitempty"`
	AppealPhotos []string `json:"appeal_photos,omitempty"`
}

type appealImage struct {
	Name string
	Path string
	Data []byte
}

type appealBatchRequest struct {
	Single []string `json:"single"`
	Multi  []string `json:"multi"`
}

type appealZipItem struct {
	Category      string
	ClassName     string
	GroupFolder   string
	RecordFolder  string
	DocName       string
	ZipName       string
	DocData       []byte
	EvidenceFiles []appealZipFile
	// SkippedImages 是 Word 打不开、没能嵌进文档的照片（证据目录里仍然有）
	SkippedImages []string
}

type appealZipFile struct {
	Name string
	Data []byte
}

// appealValidationError marks a failure caused by incomplete/incorrect record
// data (HTTP 400) as opposed to an internal error (HTTP 500).
type appealValidationError string

func (e appealValidationError) Error() string { return string(e) }

// appealStoreFile is the JSON file format: { "grade": "...", "class": "...", "templates": {...} }
type appealStoreFile struct {
	Grade     string                  `json:"grade"`
	Class     string                  `json:"class"`
	Templates map[string]appealRecord `json:"templates"`
}

type appealStore struct {
	mu      sync.Mutex
	path    string
	grade   string
	class   string
	records map[string]appealRecord
}

func (s *appealStore) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = make(map[string]appealRecord)
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	var file appealStoreFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil // ignore corrupt file
	}
	s.grade = file.Grade
	s.class = file.Class
	if file.Templates != nil {
		s.records = file.Templates
	}
	if s.migrateLegacyKeys() {
		// Persist the migrated layout immediately so the on-disk JSON matches
		// the recordID-key format; a failure here is non-fatal, the next save
		// retries the write.
		_ = s.saveLocked()
	}
	return nil
}

// migrateLegacyKeys rewrites pre-upgrade keys ("<recordID>_<names>_<sid>") to
// the recordID-only layout, merging records that used to live under several
// keys of the same record. It reports whether the map changed.
func (s *appealStore) migrateLegacyKeys() bool {
	merged := make(map[string]appealRecord, len(s.records))
	migrated := false
	for key, record := range s.records {
		recordID := appealRecordIDFromKey(key)
		if recordID != key {
			migrated = true
		}
		if existing, ok := merged[recordID]; ok {
			merged[recordID] = mergeAppealRecords(existing, record)
			migrated = true
		} else {
			merged[recordID] = record
		}
	}
	if migrated {
		s.records = merged
	}
	return migrated
}

// mergeAppealRecords unions two appeal records that belong to the same record:
// non-empty text wins, photo lists are merged without duplicates.
func mergeAppealRecords(a, b appealRecord) appealRecord {
	out := a
	if strings.TrimSpace(out.TextContent) == "" {
		out.TextContent = b.TextContent
	}
	out.DdPhotos = mergePhotoNames(out.DdPhotos, b.DdPhotos)
	out.ScreenPhotos = mergePhotoNames(out.ScreenPhotos, b.ScreenPhotos)
	out.AppealPhotos = mergePhotoNames(out.AppealPhotos, b.AppealPhotos)
	return out
}

func mergePhotoNames(base, extra []string) []string {
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, name := range append(append([]string{}, base...), extra...) {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func (s *appealStore) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *appealStore) saveLocked() error {
	file := appealStoreFile{Grade: s.grade, Class: s.class, Templates: s.records}
	if file.Templates == nil {
		file.Templates = make(map[string]appealRecord)
	}
	data, _ := json.MarshalIndent(file, "", "  ")
	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmpPath, s.path)
}

func (s *appealStore) getRecord(key string) (appealRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[key]
	return r, ok
}

func recordContainsPhoto(record appealRecord, filename string) bool {
	for _, f := range record.DdPhotos {
		if f == filename {
			return true
		}
	}
	for _, f := range record.ScreenPhotos {
		if f == filename {
			return true
		}
	}
	for _, f := range record.AppealPhotos {
		if f == filename {
			return true
		}
	}
	return false
}

func removePhotoName(names []string, target string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name != target {
			out = append(out, name)
		}
	}
	return out
}

func (s *appealStore) deleteRecord(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, key)
}

func (s *appealStore) setRecord(key string, r appealRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[string]appealRecord)
	}
	s.records[key] = r
}

// updateRecord applies mutate to the record under the store lock and persists
// the result in one critical section, so concurrent read-modify-write
// sequences (upload / delete / save) never lose updates. The mutate callback
// returns whether the key should be kept; false drops the record entirely.
func (s *appealStore) updateRecord(key string, mutate func(*appealRecord) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[string]appealRecord)
	}
	r := s.records[key]
	if mutate(&r) {
		s.records[key] = r
	} else {
		delete(s.records, key)
	}
	return s.saveLocked()
}

func (s *appealStore) getGrade() string  { s.mu.Lock(); defer s.mu.Unlock(); return s.grade }
func (s *appealStore) getClass() string  { s.mu.Lock(); defer s.mu.Unlock(); return s.class }
func (s *appealStore) setGrade(g string) { s.mu.Lock(); defer s.mu.Unlock(); s.grade = g }
func (s *appealStore) setClass(c string) { s.mu.Lock(); defer s.mu.Unlock(); s.class = c }

func appealRecordHasData(record appealRecord) bool {
	return strings.TrimSpace(record.TextContent) != "" || len(record.DdPhotos) > 0 ||
		len(record.ScreenPhotos) > 0 || len(record.AppealPhotos) > 0
}

// appealTemplateSaved reports whether the weekly list should mark a record as
// 「申诉模板已保存」. The bar is higher than "the store has an entry": the
// 申诉情况说明 must actually carry text. An entry holding only photos — or one
// auto-created by 批量导出 (an empty appealRecord) — does not count.
func appealTemplateSaved(record appealRecord, found bool) bool {
	return found && strings.TrimSpace(record.TextContent) != ""
}

func appealRecordUnrecognized(names, studentIDs string) bool {
	return strings.TrimSpace(names) == "" && strings.TrimSpace(studentIDs) == ""
}

func appealRecordIDFromKey(key string) string {
	key = strings.TrimSpace(key)
	if len(key) >= 32 {
		key = key[:32]
	}
	return key
}

func safeAppealRecordKey(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" || key == "." || key == ".." || key != filepath.Base(key) || filepath.IsAbs(key) {
		return false
	}
	for _, r := range key {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func safeAppealPhotoName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || name != filepath.Base(name) || filepath.IsAbs(name) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp" ||
		ext == ".heic" || ext == ".heif"
}

// isLowerHex reports whether s is a non-empty run of lowercase hex digits,
// matching the server-side generated photo name components (nowHexStr/randHex).
func isLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// safeDeleteAppealPhotoName validates and normalizes a delete-target photo
// name. Stored photo names are always generated server-side as
// "<16 lowercase hex>_<6 lowercase hex><ext>", so a delete request must
// reference exactly that shape. The name is first lowercased and trailing
// whitespace stripped (matching Windows filename normalization), then checked
// for path separators, whitespace, "." / ".." markers, a whitelisted
// extension, and finally that the name matches the generation layout. It
// returns the normalized name, or "" when the input is not a valid target.
func safeDeleteAppealPhotoName(raw string) string {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" || name == "." || name == ".." {
		return ""
	}
	if strings.ContainsAny(name, "/\\ \t\r\n") {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".webp", ".heic", ".heif":
	default:
		return ""
	}
	stem := strings.TrimSuffix(name, ext)
	if len(stem) != 23 || stem[16] != '_' {
		return ""
	}
	if !isLowerHex(stem[:16]) || !isLowerHex(stem[17:]) {
		return ""
	}
	return name
}

func safeAppealEvidenceDir(configDir, key string) (string, error) {
	if filepath.Clean(configDir) == "." || !safeAppealRecordKey(key) {
		return "", fmt.Errorf("申诉记录路径无效")
	}
	root, err := filepath.Abs(configDir)
	if err != nil {
		return "", fmt.Errorf("解析配置目录失败: %w", err)
	}
	// Windows 下 EvalSymlinks 会把 8.3 短名展开为长名；若 root 仍是短名，
	// pathWithin 的字典比较会误判越界。这里把 root 也统一为最终磁盘形式。
	root = canonicalDir(root)
	dir := filepath.Join(root, "evidence_"+appealRecordIDFromKey(key))
	if filepath.Dir(dir) != root {
		return "", fmt.Errorf("申诉证据目录越界")
	}
	return dir, nil
}

// canonicalDir resolves a path to its final on-disk form (expanding 8.3
// short-name components on Windows) so lexical comparisons like pathWithin
// compare like with like. Falls back to the input path when resolution fails.
func canonicalDir(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

func pathWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func safeAppealPhotoPath(configDir, key, name string) (string, string, error) {
	if !safeAppealPhotoName(name) {
		return "", "", fmt.Errorf("图片文件名无效")
	}
	dir, err := safeAppealEvidenceDir(configDir, key)
	if err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, name)
	if filepath.Dir(path) != dir {
		return "", "", fmt.Errorf("图片路径越界")
	}
	return dir, path, nil
}

func safeExistingAppealPhotoPath(configDir, key, name string) (string, error) {
	dir, path, err := safeAppealPhotoPath(configDir, key, name)
	if err != nil {
		return "", err
	}
	root, err := filepath.Abs(configDir)
	if err != nil {
		return "", err
	}
	root = canonicalDir(root)
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if !pathWithin(root, realDir) || !pathWithin(realDir, realPath) {
		return "", fmt.Errorf("图片真实路径越界")
	}
	return path, nil
}

// appealStore returns the process-wide appeal store singleton. All handlers
// share one instance so the store mutex actually serializes concurrent
// upload/delete/save operations; the JSON file is loaded (and legacy keys
// migrated) exactly once, on first use.
func (a *App) appealStore() *appealStore {
	a.appealStoreOnce.Do(func() {
		s := &appealStore{path: filepath.Join(a.ConfigDir, "docx_templates_preferences.json")}
		_ = s.load()
		a.appealStoreInst = s
	})
	return a.appealStoreInst
}

// appealConfig is the API response type (merged grade/class + per-record fields)
type appealConfig struct {
	Grade        string   `json:"grade"`
	Class        string   `json:"class"`
	TextContent  string   `json:"text_content"`
	DdPhotos     []string `json:"dd_photos,omitempty"`
	ScreenPhotos []string `json:"screen_photos,omitempty"`
	AppealPhotos []string `json:"appeal_photos,omitempty"`
}

func (a *App) GetAppealConfig(w http.ResponseWriter, r *http.Request) {
	store := a.appealStore()
	key := r.URL.Query().Get("key")
	if !safeAppealRecordKey(key) {
		writeError(w, http.StatusBadRequest, "记录标识无效")
		return
	}
	// SaveAppealConfig 只写文字/大队/区队；照片由上传、删除接口各自维护，
	// 所以这里把三类照片都原样回给前端，弹窗才能显示已上传的缩略图。
	r2, _ := store.getRecord(appealRecordIDFromKey(key))
	cfg := appealConfig{
		Grade: store.getGrade(), Class: store.getClass(),
		TextContent: r2.TextContent, DdPhotos: r2.DdPhotos,
		ScreenPhotos: r2.ScreenPhotos, AppealPhotos: r2.AppealPhotos,
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})
}

func (a *App) SaveAppealConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key         string `json:"key"`
		Grade       string `json:"grade"`
		Class       string `json:"class"`
		TextContent string `json:"text_content"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !safeAppealRecordKey(req.Key) {
		writeError(w, http.StatusBadRequest, "记录标识无效")
		return
	}
	store := a.appealStore()
	recordID := appealRecordIDFromKey(req.Key)
	store.setGrade(req.Grade)
	store.setClass(req.Class)
	if err := store.updateRecord(recordID, func(r *appealRecord) bool {
		r.TextContent = req.TextContent
		return true
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "保存配置失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// AppealPhoto 把已上传的申诉证据照片回给前端，用于在申诉弹窗里显示图片内容
// （不再只显示文件名）。文件名走和删除同一套严格校验：小写化 + 白名单扩展名 +
// 必须匹配服务端生成格式 <16位小写hex>_<6位小写hex><ext>，再用
// safeExistingAppealPhotoPath 做软链接与越界检查，因此 http.ServeFile 拿到的
// 一定是该记录证据目录内的真实文件。
func (a *App) AppealPhoto(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if !safeAppealRecordKey(key) {
		writeError(w, http.StatusBadRequest, "记录标识无效")
		return
	}
	name := safeDeleteAppealPhotoName(r.URL.Query().Get("filename"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "图片文件名无效")
		return
	}
	path, err := safeExistingAppealPhotoPath(a.ConfigDir, key, name)
	if err != nil {
		writeError(w, http.StatusNotFound, "图片不存在")
		return
	}
	// 文件名带随机串、内容不会变，但仍用 no-store：删除/重传后不至于看到缓存旧图。
	w.Header().Set("Cache-Control", "no-store")
	// Go 的 mime 表里没有 HEIC，显式给出类型，Safari 之类的浏览器才能直接显示
	if strings.EqualFold(filepath.Ext(name), ".heic") || strings.EqualFold(filepath.Ext(name), ".heif") {
		w.Header().Set("Content-Type", "image/heic")
	}
	// download=1 时按附件下载，文件名由前端给一个可读的 name（会做白名单清洗），
	// 扩展名始终取实际文件的后缀，避免被改名成别的东西。
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(appealDownloadFileName(r.URL.Query().Get("name"), name)))
	}
	http.ServeFile(w, r, path)
}

// appealDownloadFileName 生成下载时的文件名：保留中文、字母数字和 _-，其余字符丢弃，
// 扩展名沿用实际文件；清洗后为空时退回原始文件名。
func appealDownloadFileName(raw, storedName string) string {
	base := strings.TrimSpace(raw)
	if ext := filepath.Ext(base); ext != "" && strings.EqualFold(ext, filepath.Ext(storedName)) {
		base = strings.TrimSuffix(base, ext)
	}
	var builder strings.Builder
	for _, ch := range base {
		switch {
		case ch >= '0' && ch <= '9', ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z':
			builder.WriteRune(ch)
		case ch == '-' || ch == '_', ch >= 0x4e00 && ch <= 0x9fff:
			builder.WriteRune(ch)
		case ch == ' ' || ch == '/' || ch == '\\' || ch == ':' || ch == '*':
			builder.WriteRune('-')
		}
	}
	cleaned := strings.Trim(builder.String(), "-_")
	if cleaned == "" {
		return storedName
	}
	runes := []rune(cleaned)
	if len(runes) > 60 {
		cleaned = string(runes[:60])
	}
	return cleaned + filepath.Ext(storedName)
}

func (a *App) UploadAppealPhoto(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if !safeAppealRecordKey(key) {
		writeError(w, http.StatusBadRequest, "记录标识无效")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 50<<20)
	if err := r.ParseMultipartForm(50 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "文件上传解析失败")
		return
	}
	file, _, err := r.FormFile("photo")
	if err != nil {
		writeError(w, http.StatusBadRequest, "未找到上传文件")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取文件失败")
		return
	}
	// 真实格式以文件头为准，扩展名只当提示：聊天工具（企业微信／QQ）导出的图片
	// 经常被命名成 .png 实际是 JPEG，按扩展名严格比对会把正常图片挡掉。
	ext, err := detectAppealImageExt(data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}


	name := fmt.Sprintf("%s_%s%s", nowHexStr(), randHex(6), ext)
	dir, path, err := safeAppealPhotoPath(a.ConfigDir, key, name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		writeError(w, http.StatusInternalServerError, "创建图片目录失败")
		return
	}
	root, err := filepath.Abs(a.ConfigDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "解析图片目录失败")
		return
	}
	root = canonicalDir(root)
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil || !pathWithin(root, realDir) {
		writeError(w, http.StatusBadRequest, "图片目录路径无效")
		return
	}
	outputFile, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存图片失败")
		return
	}
	_, writeErr := outputFile.Write(data)
	closeErr := outputFile.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		writeError(w, http.StatusInternalServerError, "保存图片失败")
		return
	}
	// Persist photo reference immediately (read-modify-write is atomic on the
	// shared store, so concurrent uploads never lose a reference).
	photoType := r.URL.Query().Get("type")
	store := a.appealStore()
	recordID := appealRecordIDFromKey(key)
	if err := store.updateRecord(recordID, func(r *appealRecord) bool {
		switch photoType {
		case "screen":
			r.ScreenPhotos = append(r.ScreenPhotos, name)
		case "dd":
			r.DdPhotos = append(r.DdPhotos, name)
		default:
			r.AppealPhotos = append(r.AppealPhotos, name)
		}
		return true
	}); err != nil {
		_ = os.Remove(path)
		writeError(w, http.StatusInternalServerError, "保存配置失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "filename": name})
}

func (a *App) DeleteAppealPhoto(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key      string `json:"key"`
		Filename string `json:"filename"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !safeAppealRecordKey(req.Key) {
		writeError(w, http.StatusBadRequest, "记录标识无效")
		return
	}
	// Strict filename gate: normalized (lowercase, trailing whitespace
	// stripped), no path separators / whitespace / "." / "..", whitelisted
	// extension, and the name must match the server-side generated layout.
	filename := safeDeleteAppealPhotoName(req.Filename)
	if filename == "" {
		writeError(w, http.StatusBadRequest, "图片文件名无效")
		return
	}
	_, photoPath, err := safeAppealPhotoPath(a.ConfigDir, req.Key, filename)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	store := a.appealStore()

	// The record must exist in the store before anything is deleted, and the
	// photo must actually be referenced by it (the evidence directory belongs
	// to the recordID, so an unreferenced filename must never be removed).
	recordID := appealRecordIDFromKey(req.Key)
	record, ok := store.getRecord(recordID)
	if !ok {
		writeError(w, http.StatusBadRequest, "记录不存在")
		return
	}
	if !recordContainsPhoto(record, filename) {
		writeError(w, http.StatusBadRequest, "照片不存在")
		return
	}
	if err := os.Remove(photoPath); err != nil && !os.IsNotExist(err) {
		writeError(w, http.StatusInternalServerError, "删除图片失败")
		return
	}
	// Atomically remove the reference; when the record becomes empty it is
	// dropped, and the evidence directory is cleaned up afterwards.
	var removedEmpty bool
	if err := store.updateRecord(recordID, func(r *appealRecord) bool {
		r.DdPhotos = removePhotoName(r.DdPhotos, filename)
		r.ScreenPhotos = removePhotoName(r.ScreenPhotos, filename)
		r.AppealPhotos = removePhotoName(r.AppealPhotos, filename)
		removedEmpty = !appealRecordHasData(*r)
		return !removedEmpty
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "保存配置失败: "+err.Error())
		return
	}
	if removedEmpty {
		// Drop the evidence directory; a leftover directory is cosmetic, so
		// never fail the request over it.
		if evidenceDir, dirErr := safeAppealEvidenceDir(a.ConfigDir, req.Key); dirErr == nil {
			_ = os.Remove(evidenceDir)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// CleanupAppealData removes the appeal config and its evidence directory for a
// record that no longer exists (e.g. after the deduction record is deleted),
// so the store and disk never accumulate orphans.
func (a *App) CleanupAppealData(recordID string) {
	if !safeAppealRecordKey(recordID) {
		return
	}
	store := a.appealStore()
	if _, ok := store.getRecord(recordID); ok {
		store.deleteRecord(recordID)
		_ = store.save()
	}
	if dir, err := safeAppealEvidenceDir(a.ConfigDir, recordID); err == nil {
		_ = os.RemoveAll(dir)
	}
}

func (a *App) ExportAppealZip(w http.ResponseWriter, r *http.Request) {
	store := a.appealStore()

	recordID := r.URL.Query().Get("id")
	if recordID == "" {
		writeError(w, http.StatusBadRequest, "缺少记录 ID")
		return
	}
	item, _, err := a.buildAppealZipItem(recordID, store, false, nil)
	if err != nil {
		writeAppealBuildError(w, err)
		return
	}
	zipName := item.ZipName
	if zipName == ".zip" {
		zipName = cleanFn("appeal_" + recordID + ".zip")
	}
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	zf, _ := zw.Create(item.DocName)
	zf.Write(item.DocData)
	for _, evidence := range item.EvidenceFiles {
		fw, _ := zw.Create("证据/" + evidence.Name)
		fw.Write(evidence.Data)
	}
	zw.Close()

	w.Header().Set("Content-Type", "application/zip")
	setSkippedImagesHeader(w, item.SkippedImages)
	w.Header().Set("Content-Disposition", "attachment; filename=appeal.zip; filename*=UTF-8''"+url.PathEscape(zipName))
	w.Write(zipBuf.Bytes())
}

func (a *App) BatchExportAppealZip(w http.ResponseWriter, r *http.Request) {
	var req appealBatchRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Single = uniqueStrings(req.Single)
	req.Multi = uniqueStrings(req.Multi)
	if len(req.Single) == 0 && len(req.Multi) == 0 {
		writeError(w, http.StatusBadRequest, "请先勾选需要导出的扣分记录")
		return
	}

	store := a.appealStore()
	var items []*appealZipItem
	createdAny := false
	// 批量导出不再因为单条记录失败而整批中止：失败的那几条跳过，其余照常打包，
	// 失败明细写进压缩包里的「导出失败记录.txt」，并在响应头里给出条数。
	var skipped []string
	for _, id := range append(append([]string{}, req.Single...), req.Multi...) {
		item, created, err := a.buildAppealZipItem(id, store, true, nil)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s\t%s", id, err.Error()))
			continue
		}
		if created {
			createdAny = true
		}
		items = append(items, item)
	}
	if createdAny {
		if err := store.save(); err != nil {
			writeError(w, http.StatusInternalServerError, "保存默认申诉模板失败: "+err.Error())
			return
		}
	}
	if len(items) == 0 {
		detail := strings.Join(skipped, "\n")
		if detail == "" {
			detail = "没有可导出的记录"
		}
		writeError(w, http.StatusBadRequest, "所选记录全部未能导出：\n"+detail)
		return
	}

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	createdDirs := make(map[string]bool)
	for _, item := range items {
		baseParts := []string{item.Category, item.ClassName}
		if item.GroupFolder != "" {
			baseParts = append(baseParts, item.GroupFolder)
		}
		recordParts := append(baseParts, item.RecordFolder)
		addZipDirs(zw, createdDirs, recordParts...)
		recordDir := zipPath(recordParts...)
		zf, _ := zw.Create(recordDir + "/" + item.DocName)
		zf.Write(item.DocData)
		evidenceDir := recordDir + "/证据"
		addZipDirs(zw, createdDirs, append(recordParts, "证据")...)
		for _, evidence := range item.EvidenceFiles {
			fw, _ := zw.Create(evidenceDir + "/" + evidence.Name)
			fw.Write(evidence.Data)
		}
	}
	if len(skipped) > 0 {
		report, _ := zw.Create("导出失败记录.txt")
		report.Write([]byte("以下记录未能导出（未包含在本次压缩包中）：\n\n" +
			strings.Join(skipped, "\n") + "\n"))
	}
	zw.Close()

	zipName := "申诉汇总.zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Appeal-Skipped", strconv.Itoa(len(skipped)))
	var allSkippedImages []string
	for _, item := range items {
		if item != nil {
			allSkippedImages = append(allSkippedImages, item.SkippedImages...)
		}
	}
	setSkippedImagesHeader(w, allSkippedImages)
	w.Header().Set("Content-Disposition", "attachment; filename=appeal_summary.zip; filename*=UTF-8''"+url.PathEscape(zipName))
	w.Write(zipBuf.Bytes())
}

func (a *App) buildAppealZipItem(recordID string, store *appealStore, createMissing bool, onProgress func(int)) (*appealZipItem, bool, error) {
	recordDate, recordContent, recordNames, recordStudentIDs, recordLabel, isSchool, err := a.appealRecordInfo(recordID)
	if err != nil {
		return nil, false, err
	}
	// Appeal data is keyed by the record ID alone; the evidence directory is
	// derived from the same ID, so photos survive record renames/edits.
	r2, found := store.getRecord(recordID)
	created := false
	if !found && createMissing {
		store.setRecord(recordID, appealRecord{})
		found = true
		created = true
	}
	grade := store.getGrade()
	class := store.getClass()
	dateMD := monthDay(recordDate)
	unrecognized := appealRecordUnrecognized(recordNames, recordStudentIDs)
	displayNames := recordNames
	if unrecognized {
		displayNames = "未认定"
	}

	var docName, zipName, recordFolder, groupFolder, category string
	if isSchool {
		// 校督文件名按校监下发表单的列序拼：学号 姓名 寝室号 违纪事项 日期，
		// 段间用空格分隔，取不到内容的段直接省略（不会留下连续空格）。
		base := a.appealSchoolBaseName(recordStudentIDs, displayNames, recordLabel, recordContent, dateMD)
		if base == "" {
			base = cleanFn("未认定" + recordID)
		}
		docName = cleanFn(base + ".doc")
		zipName = cleanFn(base + ".zip")
		recordFolder = cleanFn(base)
		category = "校督"
	} else {
		docName = cleanFn(fmt.Sprintf("%s%s.doc", dateMD, recordContent))
		if unrecognized {
			zipName = cleanFn("未认定.zip")
			groupFolder = "未认定"
		} else {
			zipName = cleanFn(fmt.Sprintf("%s%s.zip", recordNames, recordStudentIDs))
			groupFolder = appealGroupFolder(recordNames, recordStudentIDs)
		}
		recordFolder = cleanFn(fmt.Sprintf("%s%s", dateMD, recordContent))
		category = "大队督察"
	}
	if zipName == ".zip" {
		zipName = cleanFn("appeal_" + recordID + ".zip")
	}

	template := squadAppealTemplate
	screenImages := a.loadAppealImages(recordID, r2.ScreenPhotos)
	ddImages := a.loadAppealImages(recordID, r2.DdPhotos)
	appealImages := a.loadAppealImages(recordID, r2.AppealPhotos)
	// 「扣分项目截图」与「扣分照片」在校督模板里插到同一个位置 <photo1>，先截图后照片。
	photoImages := append(append([]appealImage{}, screenImages...), ddImages...)
	if isSchool {
		// 校督申诉必须同时具备「扣分项目截图」与「扣分照片」，缺一不允许导出。
		if reason := schoolPhotoMissingReason(screenImages, ddImages); reason != "" {
			return nil, created, appealValidationError(reason)
		}
		template = schoolAppealTemplate
	}
	// 申请日期取扣分记录本身的日期（只取日期部分）
	recordDateOnly := recordDate
	if len(recordDateOnly) > 10 {
		recordDateOnly = recordDateOnly[:10]
	}
	docData, skippedImages, err := fillAppealDoc(template, grade, class, displayNames, recordStudentIDs, dateMD, recordDateOnly, recordContent, r2.TextContent, isSchool, photoImages, appealImages, onProgress)
	if err != nil {
		return nil, created, fmt.Errorf("生成申诉模板失败: %w", err)
	}
	// 证据目录与大队督察保持一致：两类照片都随包导出。
	evidenceImages := append(append([]appealImage{}, photoImages...), appealImages...)
	evidence := appealEvidenceFiles(evidenceImages)
	return &appealZipItem{
		Category:      category,
		ClassName:     appealClassFolder(class),
		GroupFolder:   groupFolder,
		RecordFolder:  recordFolder,
		DocName:       docName,
		ZipName:       zipName,
		DocData:       docData,
		EvidenceFiles: evidence,
		SkippedImages: skippedImages,
	}, created, nil
}

// setSkippedImagesHeader 把「Word 没能嵌入的照片」写进响应头，前端据此提示用户：
// 这些图片只是没进 Word，导出的「证据」目录里仍然有。
func setSkippedImagesHeader(w http.ResponseWriter, names []string) {
	if len(names) == 0 {
		return
	}
	w.Header().Set("X-Appeal-Skipped-Images", url.QueryEscape(strings.Join(names, ",")))
}
func writeAppealBuildError(w http.ResponseWriter, err error) {
	var invalid appealValidationError
	if errors.As(err, &invalid) {
		writeError(w, http.StatusBadRequest, invalid.Error())
		return
	}
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "申诉记录不存在")
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

// schoolPhotoMissingReason 返回校督申诉缺照片的原因；两类都齐时返回空串。
func schoolPhotoMissingReason(screenImages, ddImages []appealImage) string {
	var missing []string
	if len(screenImages) == 0 {
		missing = append(missing, "扣分项目截图")
	}
	if len(ddImages) == 0 {
		missing = append(missing, "扣分照片")
	}
	if len(missing) == 0 {
		return ""
	}
	return "校督申诉导出需要同时上传「扣分项目截图」和「扣分照片」，缺少：" + strings.Join(missing, "、")
}

func appealEvidenceFiles(images []appealImage) []appealZipFile {
	files := make([]appealZipFile, 0, len(images))
	seen := make(map[string]bool)
	for _, image := range images {
		if image.Name == "" || len(image.Data) == 0 || seen[image.Name] {
			continue
		}
		seen[image.Name] = true
		files = append(files, appealZipFile{Name: image.Name, Data: image.Data})
	}
	return files
}

func monthDay(value string) string {
	if len(value) >= 10 {
		return strings.Replace(value[5:10], "-", ".", 1)
	}
	if len(value) > 5 {
		return strings.Replace(value[5:], "-", ".", 1)
	}
	return ""
}

func uniqueStrings(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result
}

func appealClassFolder(value string) string {
	value = cleanFn(strings.TrimSpace(value))
	if value == "" {
		return "未设置区队"
	}
	return value
}

// joinAppealNameParts 用单个空格拼接各段，空段直接省略，因此不会出现连续空格。
func joinAppealNameParts(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, " ")
}

// appealSchoolBaseName 组装校督导出文档/文件夹的基本名，列序与校监下发表单标题
// 一致：学号 姓名 寝室号 违纪事项 日期。
func (a *App) appealSchoolBaseName(studentIDs, displayNames, recordLabel, content, dateMD string) string {
	return joinAppealNameParts(studentIDs, displayNames, a.appealDormNumber(recordLabel), content, dateMD)
}

// normalizeDormToken 归一化校督扣分表里写寝室号的几种写法：「10#101」「10＃101」
// →「10101」，「3-201」→「3201」，并去掉两端与中间的空格（含全角）。
func normalizeDormToken(value string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '#', '＃', '-', '－', ' ', '\t', '\u3000', '\u00a0':
			return -1
		}
		return r
	}, strings.TrimSpace(value))
}

// appealDormNumber 判断校督扣分记录自身「姓名」列里写的是不是寝室号。扣分表表示
// 寝室有两种写法（「xx#xxx」和「xxxxx」），先把 # 之类的分隔符去掉，再拿原值和
// 归一值分别到 dorm 表里查，只有查得到才算数；查不到就返回空串（文件名里不加
// 这一段）。认定到的学生姓名、区队名都查不到，自然会被排除。
func (a *App) appealDormNumber(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	dorms, err := models.ListDorms(a.DB)
	if err != nil {
		return ""
	}
	normalized := normalizeDormToken(raw)
	for _, dorm := range dorms {
		name := strings.TrimSpace(dorm.Name)
		if name == "" {
			continue
		}
		if name == raw || (normalized != "" && name == normalized) {
			return name
		}
	}
	return ""
}

func appealGroupFolder(names, ids string) string {
	nameParts := splitNonEmpty(names)
	idParts := splitNonEmpty(ids)
	if len(nameParts) == 0 || len(nameParts) != len(idParts) {
		fallback := cleanFn(strings.TrimSpace(names) + strings.TrimSpace(ids))
		if fallback == "" {
			return "未分组"
		}
		return fallback
	}
	type member struct {
		name string
		id   string
	}
	members := make([]member, 0, len(nameParts))
	for i := range nameParts {
		members = append(members, member{name: nameParts[i], id: idParts[i]})
	}
	sort.SliceStable(members, func(i, j int) bool {
		if members[i].id == members[j].id {
			return members[i].name < members[j].name
		}
		return members[i].id < members[j].id
	})
	sortedNames := make([]string, 0, len(members))
	sortedIDs := make([]string, 0, len(members))
	for _, item := range members {
		sortedNames = append(sortedNames, item.name)
		sortedIDs = append(sortedIDs, item.id)
	}
	return cleanFn(strings.Join(sortedNames, ",") + "(" + strings.Join(sortedIDs, ",") + ")")
}

func splitNonEmpty(value string) []string {
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			result = append(result, part)
		}
	}
	return result
}

func zipPath(parts ...string) string {
	nonEmpty := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.Trim(part, "/")
		if part != "" {
			nonEmpty = append(nonEmpty, part)
		}
	}
	return strings.Join(nonEmpty, "/")
}

func addZipDirs(zw *zip.Writer, created map[string]bool, parts ...string) {
	for index := 1; index <= len(parts); index++ {
		dir := zipPath(parts[:index]...)
		if dir == "" || created[dir] {
			continue
		}
		if entry, err := zw.Create(dir + "/"); err == nil {
			_, _ = entry.Write(nil)
			created[dir] = true
		}
	}
}

func (a *App) loadAppealImages(key string, names []string) []appealImage {
	if len(names) == 0 {
		return nil
	}
	images := make([]appealImage, 0, len(names))
	for _, name := range names {
		path, err := safeExistingAppealPhotoPath(a.ConfigDir, key, name)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if _, err := detectAppealImageExt(data); err != nil {
			continue
		}
		images = append(images, appealImage{
			Name: name,
			Path: path,
			Data: data,
		})
	}
	return images
}

// appealRecordInfo derives all filename fields from the record ID. recordLabel
// is the record's own 「姓名」列原文：校督扣分表经常在那里写寝室号（如
// 「10#101」「10101」），而认定到的学生姓名来自 ownership 关联，两者不是一回事。
func (a *App) appealRecordInfo(id string) (date, content, names, studentIDs, recordLabel string, isSchool bool, err error) {
	var ids string
	err = a.DB.QueryRow(`
		SELECT r.submit_date, r.content, r.student_name,
		       COALESCE(GROUP_CONCAT(o.student_id, ','), ''),
		       COALESCE(GROUP_CONCAT(s.stu_name, ','), '')
		FROM police_style_records_single_subrecords r
		LEFT JOIN ownership_single_subrecords o ON o.record_id = r.id
		LEFT JOIN students s ON s.id = o.student_id
		WHERE r.id = ?
		GROUP BY r.id, r.submit_date, r.content, r.student_name`, id).Scan(&date, &content, &recordLabel, &ids, &names)
	if err == nil {
		return date, content, names, ids, recordLabel, strings.HasPrefix(id, "xd_"), nil
	}
	if err != sql.ErrNoRows {
		return "", "", "", "", "", false, err
	}

	// Multi-deduction IDs identify a parent record; students are attached to
	// its child records, so collect each student once in database order.
	err = a.DB.QueryRow(`SELECT submit_date, content, dorm_name FROM police_style_records_multi_subrecords WHERE id = ?`, id).Scan(&date, &content, &recordLabel)
	if err != nil {
		return "", "", "", "", "", false, err
	}
	rows, queryErr := a.DB.Query(`
		SELECT o.student_id, s.stu_name
		FROM subrecords_for_police_style_records_multi_subrecords sr
		JOIN ownership_multi_subrecords o ON o.subrecord_id = sr.id
		JOIN students s ON s.id = o.student_id
		WHERE sr.belongs_to = ?
		ORDER BY sr.id, o.student_id`, id)
	if queryErr != nil {
		return "", "", "", "", "", false, queryErr
	}
	defer rows.Close()
	seen := make(map[string]bool)
	var idParts, nameParts []string
	for rows.Next() {
		var studentID, studentName string
		if scanErr := rows.Scan(&studentID, &studentName); scanErr != nil {
			return "", "", "", "", "", false, scanErr
		}
		if seen[studentID] {
			continue
		}
		seen[studentID] = true
		idParts = append(idParts, studentID)
		nameParts = append(nameParts, studentName)
	}
	if err = rows.Err(); err != nil {
		return "", "", "", "", "", false, err
	}
	return date, content, strings.Join(nameParts, ","), strings.Join(idParts, ","), recordLabel, false, nil
}

// detectAppealImageExt 按文件头判断真实图片格式，返回与之匹配的扩展名。
// 认 JPG / PNG / WEBP / HEIC；扩展名不参与校验，存储时统一用这里判出来的那个。
// HEIC 只做格式校验，原样落盘（不转换格式）。
func detectAppealImageExt(data []byte) (string, error) {
	if len(data) >= 12 && data[8] == 'W' && data[9] == 'E' && data[10] == 'B' && data[11] == 'P' {
		return ".webp", nil
	}
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xD8 {
		return ".jpg", nil
	}
	if len(data) >= 8 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' {
		return ".png", nil
	}
	// HEIC/HEIF 是 ISO BMFF 容器：第 4~8 字节固定 "ftyp"，随后 4 字节是 major brand。
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "hevm", "hevs", "mif1", "msf1", "mif2":
			return ".heic", nil
		}
	}
	return "", fmt.Errorf("无法识别的图片格式，仅支持 JPG / PNG / WEBP / HEIC")
}

type wordAppealConfig struct {
	DocPath           string            `json:"doc_path"`
	OutputPath        string            `json:"output_path"`
	Values            map[string]string `json:"values"`
	PhotoPaths        []string          `json:"photo_paths"`
	AppealPhotoPaths  []string          `json:"appeal_photo_paths"`
	PhotoMarker       string            `json:"photo_marker"`
	AppealPhotoMarker string            `json:"appeal_photo_marker"`
	// FitOnePage 为 true 时，插入照片后若文档超过一页，就等比缩小所有已插入的
	// 图片直到复议表回到一页内（校督模板用）。
	FitOnePage bool `json:"fit_one_page"`
}

func fillAppealDoc(template []byte, grade, class, names, studentIDs, date, recordDate, content, textContent string, isSchool bool, photoImages, appealImages []appealImage, onProgress func(int)) ([]byte, []string, error) {
	values := map[string]string{
		"<grade>":            grade,
		"<date>":             date,
		"<class>":            class,
		"<student_ids_name>": names,
		"<student_id>":       studentIDs,
		"<record_date>":      recordDate,
		"<record_content>":   content,
		"<text_content>":     textContent,
	}
	// 大队督察模板用 <photo>/<photo_appeal>，校督模板用 <photo1>/<photo2>。
	photoMarker, appealPhotoMarker := "<photo>", "<photo_appeal>"
	if isSchool {
		photoMarker, appealPhotoMarker = "<photo1>", "<photo2>"
	}
	// 只有校督模板要求整张复议表压在一页内。
	return renderAppealDocWithWord(template, values, appealImagePaths(photoImages), appealImagePaths(appealImages), photoMarker, appealPhotoMarker, isSchool, onProgress)
}

func appealImagePaths(images []appealImage) []string {
	paths := make([]string, 0, len(images))
	for _, image := range images {
		if image.Path != "" {
			paths = append(paths, image.Path)
		}
	}
	return paths
}

func renderAppealDocWithWord(template []byte, values map[string]string, photoPaths, appealPhotoPaths []string, photoMarker, appealPhotoMarker string, fitOnePage bool, onProgress func(int)) ([]byte, []string, error) {
	tempDir, err := os.MkdirTemp("", "appeal_doc_*")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(tempDir)

	docPath := filepath.Join(tempDir, "template.doc")
	outputPath := filepath.Join(tempDir, "output.doc")
	configPath := filepath.Join(tempDir, "config.json")
	scriptPath := filepath.Join(tempDir, "render.ps1")
	if err := os.WriteFile(docPath, template, 0644); err != nil {
		return nil, nil, err
	}
	config := wordAppealConfig{
		DocPath:           docPath,
		OutputPath:        outputPath,
		Values:            values,
		PhotoPaths:        photoPaths,
		AppealPhotoPaths:  appealPhotoPaths,
		PhotoMarker:       photoMarker,
		AppealPhotoMarker: appealPhotoMarker,
		FitOnePage:        fitOnePage,
	}
	configData, err := json.Marshal(config)
	if err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(configPath, configData, 0644); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(scriptPath, []byte(wordRenderScript), 0644); err != nil {
		return nil, nil, err
	}

	powerShell, err := exec.LookPath("powershell.exe")
	if err != nil {
		powerShell, err = exec.LookPath("pwsh.exe")
		if err != nil {
			return nil, nil, fmt.Errorf("未找到 PowerShell，无法调用 Word 插入图片")
		}
	}
	cmd := exec.Command(powerShell, "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath, configPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	var lines []string
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		// 进度行只用于刷新进度条，不计入错误信息
		if strings.HasPrefix(line, "PROGRESS:") {
			if onProgress != nil {
				if percent, convErr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "PROGRESS:"))); convErr == nil {
					onProgress(percent)
				}
			}
			continue
		}
		lines = append(lines, line)
	}
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(strings.Join(lines, "\n"))
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, nil, fmt.Errorf("Word 插入图片失败: %s", msg)
	}
	output := []byte(strings.Join(lines, "\n"))
	// Word 打不开的图片（例如没装 HEIF 扩展时的 HEIC）脚本会跳过并在这里报名字，
	// 这些文件仍会在导出的「证据」目录里，只是没嵌进 Word。
	var skippedImages []string
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "SKIPPED_IMAGES:") {
			for _, name := range strings.Split(strings.TrimPrefix(line, "SKIPPED_IMAGES:"), ",") {
				if name = strings.TrimSpace(name); name != "" {
					skippedImages = append(skippedImages, name)
				}
			}
		}
	}
	if len(skippedImages) > 0 {
		log.Printf("[申诉导出] 以下图片无法插入 Word，已跳过（证据包中仍包含）：%s", strings.Join(skippedImages, "、"))
	}
	docData, readErr := os.ReadFile(outputPath)
	if readErr != nil {
		return nil, nil, readErr
	}
	return docData, skippedImages, nil
}

const wordRenderScript = `
$ErrorActionPreference = 'Stop'
$cfg = Get-Content -LiteralPath $args[0] -Raw -Encoding UTF8 | ConvertFrom-Json
$word = $null
$doc = $null
# Progress lines go to stdout as "PROGRESS: <0..100>" so the Go side can show a
# progress bar while Word works. Keep this script ASCII-only.
function Write-Progress-Line([int]$percent) {
  [Console]::Out.WriteLine("PROGRESS: " + $percent)
  [Console]::Out.Flush()
}
$script:insertedCount = 0
$script:totalImages = @($cfg.photo_paths).Count + @($cfg.appeal_photo_paths).Count
try {
  $word = New-Object -ComObject Word.Application
  $word.Visible = $false
  $word.DisplayAlerts = 0
  $doc = $word.Documents.Open($cfg.doc_path, $false, $false)
  Write-Progress-Line 10

  function Replace-DocText($doc, [string]$findText, [string]$replaceText) {
    # Text-only replacement: assigning Range.Text keeps the character font
    # (incl. FZXiaoBiaoSong) and paragraph format of the original placeholder,
    # and unlike Word Find/Replace it has no 255-character limit.
    $range = $doc.Content
    while ($true) {
      $find = $range.Find
      $find.ClearFormatting()
      $find.Text = $findText
      $find.Forward = $true
      $find.Wrap = 0
      $find.Format = $false
      $find.MatchCase = $false
      $find.MatchWholeWord = $false
      $find.MatchWildcards = $false
      if (-not $find.Execute()) {
        break
      }
      $range.Text = $replaceText
      $range.SetRange($range.End, $doc.Content.End)
    }
  }

  function Insert-DocImages($doc, [string]$marker, $paths) {
    if ([string]::IsNullOrWhiteSpace($marker)) {
      return
    }
    $range = $doc.Content
    $find = $range.Find
    $find.ClearFormatting()
    $find.Text = $marker
    $find.Forward = $true
    $find.Wrap = 0
    $find.Format = $false
    if (-not $find.Execute()) {
      return
    }
    # Max display width: the width of the table cell holding the marker. The
    # photo rows of both templates are merged cells spanning the whole table,
    # so this is the table width; fall back to the page text width.
    $maxWidth = 0
    if ($range.Information(12) -and $range.Cells.Count -gt 0) {
      $maxWidth = $range.Cells.Item(1).Width
    }
    if ($maxWidth -le 0) {
      try { $maxWidth = $doc.PageSetup.TextColumns.Item(1).Width } catch { $maxWidth = 460 }
    }
    if ($maxWidth -le 0) {
      $maxWidth = 460
    }
    # Photos are capped at 90% of the table width. Note: the render.ps1 file is
    # written without a BOM and is read by Windows PowerShell as ANSI, so this
    # script must stay ASCII-only.
    $maxPhotoWidth = $maxWidth * 0.9
    $insert = $range.Duplicate
    $insert.Text = ''
    foreach ($path in @($paths)) {
      if ([string]::IsNullOrWhiteSpace($path)) {
        continue
      }
      if (-not [System.IO.File]::Exists($path)) {
        continue
      }
      # Word cannot decode some formats (e.g. HEIC without the HEIF codec).
      # A failed insert must not abort the whole export: skip the picture,
      # remember its name, and keep going. The evidence zip still carries it.
      $shape = $null
      try {
        $shape = $doc.InlineShapes.AddPicture($path, $false, $true, $insert)
      } catch {
        $script:skipped += ,([System.IO.Path]::GetFileName($path))
        continue
      }
      if ($shape -eq $null) {
        $script:skipped += ,([System.IO.Path]::GetFileName($path))
        continue
      }
      # Scale proportionally once the natural width exceeds 90% of the table
      # width (Word snaps Width to 0.5pt, so subtract another 0.5pt to stay
      # strictly under the cap); narrower pictures keep their natural size.
      if ($shape.Width -gt $maxPhotoWidth) {
        $target = $maxPhotoWidth - 0.5
        if ($target -le 0) {
          $target = $maxPhotoWidth
        }
        $ratio = $target / $shape.Width
        $shape.Width = $target
        $shape.Height = $shape.Height * $ratio
      }
      $insert.SetRange($shape.Range.End, $shape.Range.End)
      $insert.InsertParagraphAfter()
      $insert.SetRange($insert.End, $insert.End)
      # Remember the post-cap size so Fit-OnePage can scale from a fixed basis.
      $script:inserted += ,@{ Shape = $shape; Width = $shape.Width; Height = $shape.Height }
      $script:insertedCount = $script:insertedCount + 1
      if ($script:totalImages -gt 0) {
        $pct = 20 + [int](70 * $script:insertedCount / $script:totalImages)
        Write-Progress-Line $pct
      }
    }
  }

  function Set-PhotoScale($scale) {
    foreach ($item in $script:inserted) {
      $item.Shape.Width = $item.Width * $scale
      $item.Shape.Height = $item.Height * $scale
    }
  }

  function Get-DocPages($doc) {
    $doc.Repaginate()
    return [int]$doc.ComputeStatistics(2)
  }

  # Shrink every inserted photo uniformly until the whole form fits on one page,
  # using a binary search so the photos stay as large as possible. The 90% width
  # cap alone does not bound the height: two photo rows can easily spill onto a
  # second page, so pagination is the only reliable measurement.
  function Fit-OnePage($doc) {
    if ($script:inserted.Count -eq 0) {
      return
    }
    if ((Get-DocPages $doc) -le 1) {
      return
    }
    $low = 0.02
    $high = 1.0
    for ($i = 0; $i -lt 12; $i++) {
      $mid = ($low + $high) / 2
      Set-PhotoScale $mid
      if ((Get-DocPages $doc) -le 1) {
        $low = $mid
      } else {
        $high = $mid
      }
    }
    Set-PhotoScale $low
    $doc.Repaginate()
  }

  $script:inserted = @()
  $script:skipped = @()

  foreach ($prop in $cfg.values.PSObject.Properties) {
    Replace-DocText $doc $prop.Name ([string]$prop.Value)
  }
  Write-Progress-Line 20
  Insert-DocImages $doc $cfg.photo_marker $cfg.photo_paths
  Insert-DocImages $doc $cfg.appeal_photo_marker $cfg.appeal_photo_paths
  if ($cfg.fit_one_page) {
    Fit-OnePage $doc
  }

  Write-Progress-Line 95
  $doc.SaveAs2($cfg.output_path, 0)
  Write-Progress-Line 100
  if ($script:skipped.Count -gt 0) {
    [Console]::Error.WriteLine("SKIPPED_IMAGES: " + ($script:skipped -join ", "))
  }
  $doc.Close($false)
  $doc = $null
  $word.Quit()
  $word = $null
} finally {
  if ($doc -ne $null) {
    try { $doc.Close($false) } catch {}
  }
  if ($word -ne $null) {
    try { $word.Quit() } catch {}
  }
}
`

func cleanFn(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune("/\\:*?\"<>|", r) {
			return '_'
		}
		return r
	}, s)
}

func nowHexStr() string    { b := make([]byte, 8); rand.Read(b); return fmt.Sprintf("%x", b) }
func randHex(n int) string { b := make([]byte, (n+1)/2); rand.Read(b); return fmt.Sprintf("%x", b)[:n] }
