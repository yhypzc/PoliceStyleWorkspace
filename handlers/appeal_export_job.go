package handlers

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// appealExportJob 是一次「申诉模板导出」的后台任务。
//
// 导出慢在 Word COM 上（每条记录要开一次 Word），所以改成：POST 建任务 →
// 前端轮询进度 → 完成后单独下载。进度来自 PowerShell 脚本 stdout 的
// "PROGRESS: <0..100>" 行（见 wordRenderScript）。
type appealExportJob struct {
	mu        sync.Mutex
	id        string
	kind      string // single | batch
	total     int
	done      int
	percent   int    // 0..100
	step      string // 当前在做什么（给前端显示）
	status    string // running | done | error
	message   string // 出错信息
	zipData   []byte
	zipName   string
	skipped   int
	images    []string // Word 无法嵌入的照片
	createdAt time.Time
}

type appealExportJobStore struct {
	mu   sync.Mutex
	jobs map[string]*appealExportJob
}

func newAppealExportJobStore() *appealExportJobStore {
	return &appealExportJobStore{jobs: map[string]*appealExportJob{}}
}

func (s *appealExportJobStore) add(job *appealExportJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	// 顺手清理 30 分钟前的任务
	for id, existing := range s.jobs {
		if now.Sub(existing.createdAt) > 30*time.Minute {
			delete(s.jobs, id)
		}
	}
	s.jobs[job.id] = job
}

func (s *appealExportJobStore) get(id string) (*appealExportJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	return job, ok
}

func (s *appealExportJobStore) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, id)
}

// StartAppealExportJob 建一个导出任务并在后台跑。
func (a *App) StartAppealExportJob(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     string   `json:"id"`
		Single []string `json:"single"`
		Multi  []string `json:"multi"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	single := uniqueStrings(req.Single)
	multi := uniqueStrings(req.Multi)
	if req.ID != "" {
		single = []string{req.ID}
		multi = nil
	}
	if len(single) == 0 && len(multi) == 0 {
		writeError(w, http.StatusBadRequest, "请先选择需要导出的扣分记录")
		return
	}
	kind := "single"
	if req.ID == "" {
		kind = "batch"
	}
	id := randomHex(12)
	job := &appealExportJob{
		id:        id,
		kind:      kind,
		total:     len(single) + len(multi),
		status:    "running",
		step:      "准备导出…",
		createdAt: time.Now(),
	}
	a.exportJobs.add(job)
	go a.runAppealExportJob(job, single, multi)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": job.id, "total": job.total})
}

// AppealExportJobStatus 返回任务进度。
func (a *App) AppealExportJobStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := a.exportJobs.get(r.PathValue("job"))
	if !ok {
		writeError(w, http.StatusNotFound, "导出任务不存在或已过期")
		return
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"status":  job.status,
		"percent": job.percent,
		"step":    job.step,
		"done":    job.done,
		"total":   job.total,
		"message": job.message,
		"skipped": job.skipped,
		"images":  job.images,
	})
}

// AppealExportJobDownload 取回导出结果（下载后任务即被清理）。
func (a *App) AppealExportJobDownload(w http.ResponseWriter, r *http.Request) {
	job, ok := a.exportJobs.get(r.PathValue("job"))
	if !ok {
		writeError(w, http.StatusNotFound, "导出任务不存在或已过期")
		return
	}
	job.mu.Lock()
	status, data, name := job.status, job.zipData, job.zipName
	job.mu.Unlock()
	if status != "done" || len(data) == 0 {
		writeError(w, http.StatusBadRequest, "导出尚未完成")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=appeal.zip; filename*=UTF-8''"+url.PathEscape(name))
	_, _ = w.Write(data)
	a.exportJobs.remove(job.id)
}

// runAppealExportJob 逐条生成、按进度回写任务状态。
func (a *App) runAppealExportJob(job *appealExportJob, single, multi []string) {
	setStep := func(percent int, step string) {
		job.mu.Lock()
		if percent > job.percent {
			job.percent = percent
		}
		job.step = step
		job.mu.Unlock()
	}
	fail := func(message string) {
		job.mu.Lock()
		job.status = "error"
		job.message = message
		job.mu.Unlock()
	}

	ids := append(append([]string{}, single...), multi...)
	store := a.appealStore()
	items := make([]*appealZipItem, 0, len(ids))
	var skippedRecords []string
	createdAny := false
	for index, id := range ids {
		base := float64(index) / float64(len(ids)) * 100
		span := 100.0 / float64(len(ids))
		setStep(int(base), fmt.Sprintf("正在生成申诉模板 %d/%d", index+1, len(ids)))
		item, created, err := a.buildAppealZipItem(id, store, true, func(percent int) {
			// 单条内部的进度（Word 阶段 0~100）映射到整批的区间里，最多到 99
			value := int(base + span*float64(percent)/100)
			if value > 99 {
				value = 99
			}
			setStep(value, fmt.Sprintf("正在生成申诉模板 %d/%d", index+1, len(ids)))
		})
		if err != nil {
			skippedRecords = append(skippedRecords, fmt.Sprintf("%s\t%s", id, err.Error()))
			continue
		}
		if created {
			createdAny = true
		}
		items = append(items, item)
	}
	if createdAny {
		if err := store.save(); err != nil {
			fail("保存默认申诉模板失败: " + err.Error())
			return
		}
	}
	if len(items) == 0 {
		detail := strings.Join(skippedRecords, "\n")
		if detail == "" {
			detail = "没有可导出的记录"
		}
		fail("所选记录全部未能导出：\n" + detail)
		return
	}

	setStep(99, "正在打包…")
	zipData, zipName, skippedImages, err := a.assembleAppealZip(items, skippedRecords, job.kind)
	if err != nil {
		fail("压缩包生成失败: " + err.Error())
		return
	}

	job.mu.Lock()
	job.zipData = zipData
	job.zipName = zipName
	job.skipped = len(skippedRecords)
	job.images = skippedImages
	job.done = len(items)
	job.percent = 100
	job.status = "done"
	job.step = "导出完成"
	job.mu.Unlock()
}

// assembleAppealZip 把各条记录的打好的文档与证据照片装进压缩包。
func (a *App) assembleAppealZip(items []*appealZipItem, skippedRecords []string, kind string) ([]byte, string, []string, error) {
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	createdDirs := make(map[string]bool)
	var skippedImages []string
	zipName := "申诉汇总.zip"
	if kind == "single" {
		zipName = items[0].ZipName
		if zipName == "" || zipName == ".zip" {
			zipName = cleanFn("appeal_" + items[0].DocName + ".zip")
		}
	}
	for _, item := range items {
		baseParts := []string{item.Category, item.ClassName}
		if item.GroupFolder != "" {
			baseParts = append(baseParts, item.GroupFolder)
		}
		recordParts := append(baseParts, item.RecordFolder)
		addZipDirs(zw, createdDirs, recordParts...)
		recordDir := zipPath(recordParts...)
		zf, _ := zw.Create(recordDir + "/" + item.DocName)
		_, _ = zf.Write(item.DocData)
		evidenceDir := recordDir + "/证据"
		addZipDirs(zw, createdDirs, append(recordParts, "证据")...)
		for _, evidence := range item.EvidenceFiles {
			fw, _ := zw.Create(evidenceDir + "/" + evidence.Name)
			_, _ = fw.Write(evidence.Data)
		}
		skippedImages = append(skippedImages, item.SkippedImages...)
	}
	if len(skippedRecords) > 0 {
		report, _ := zw.Create("导出失败记录.txt")
		_, _ = report.Write([]byte("以下记录未能导出（未包含在本次压缩包中）：\n\n" +
			strings.Join(skippedRecords, "\n") + "\n"))
	}
	if err := zw.Close(); err != nil {
		return nil, "", nil, err
	}
	return zipBuf.Bytes(), zipName, skippedImages, nil
}
