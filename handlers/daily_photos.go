package handlers

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// dailyPhotoProject 是「某一天的一条扣分记录」，导出时按它建目录/文件。
type dailyPhotoProject struct {
	Name   string   // 项目名称（扣分项目文本，整体差带上寝室名）
	Record string   // 记录 ID，用来找证据照片
	Photos []string // 照片文件名
}

// ExportDailyPhotos 把某一天（常规扣分 + 寝室整体差）的照片打成一个压缩包。
//
// 目录结构：
//
//	yyyy.mm.dd照片/
//	    项目名称.jpg            <- 该项目只有一张照片
//	    项目名称/               <- 该项目有多张照片
//	        1.jpg
//	        2.png
func (a *App) ExportDailyPhotos(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("date"))
	if raw == "" {
		writeError(w, http.StatusBadRequest, "缺少日期")
		return
	}
	day, err := time.ParseInLocation("2006-01-02", raw, time.Local)
	if err != nil {
		writeError(w, http.StatusBadRequest, "日期格式无效，应为 YYYY-MM-DD")
		return
	}
	dayStart := day.Format("2006-01-02 00:00:00")
	dayEnd := day.AddDate(0, 0, 1).Format("2006-01-02 00:00:00")

	projects, err := a.collectDailyPhotoProjects(dayStart, dayEnd)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	root := day.Format("2006.01.02") + "照片"
	var buffer bytes.Buffer
	zw := zip.NewWriter(&buffer)
	used := map[string]bool{}
	photoCount := 0
	for _, project := range projects {
		if len(project.Photos) == 0 {
			continue
		}
		base := uniqueDailyPhotoName(sanitizeDailyPhotoName(project.Name), used)
		for index, photo := range project.Photos {
			path, err := safeExistingAppealPhotoPath(a.ConfigDir, project.Record, photo)
			if err != nil {
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			ext := strings.ToLower(filepath.Ext(photo))
			var entry string
			if len(project.Photos) == 1 {
				// 只有一张照片：不建子文件夹，直接以项目名称命名
				entry = fmt.Sprintf("%s/%s%s", root, base, ext)
			} else {
				entry = fmt.Sprintf("%s/%s/%d%s", root, base, index+1, ext)
			}
			writer, err := zw.Create(entry)
			if err != nil {
				continue
			}
			if _, err := writer.Write(data); err != nil {
				continue
			}
			photoCount++
		}
	}
	if err := zw.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "压缩包生成失败: "+err.Error())
		return
	}
	if photoCount == 0 {
		writeError(w, http.StatusNotFound, day.Format("2006-01-02")+" 没有可导出的照片")
		return
	}
	fileName := root + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Exported-Photos", strconv.Itoa(photoCount))
	w.Header().Set("Content-Disposition", "attachment; filename=photos.zip; filename*=UTF-8''"+url.PathEscape(fileName))
	_, _ = w.Write(buffer.Bytes())
}

// collectDailyPhotoProjects 取出某一天的全部扣分记录（含寝室整体差子项）及其照片。
func (a *App) collectDailyPhotoProjects(dayStart, dayEnd string) ([]dailyPhotoProject, error) {
	store := a.appealStore()
	projects := make([]dailyPhotoProject, 0, 32)
	seen := map[string]bool{}

	appendProject := func(recordID, name string) {
		if recordID == "" || seen[recordID] {
			return
		}
		record, ok := store.getRecord(recordID)
		if !ok {
			return
		}
		photos := make([]string, 0, 4)
		added := map[string]bool{}
		for _, group := range [][]string{record.DdPhotos, record.ScreenPhotos, record.AppealPhotos} {
			for _, photo := range group {
				if photo == "" || added[photo] {
					continue
				}
				added[photo] = true
				photos = append(photos, photo)
			}
		}
		if len(photos) == 0 {
			return
		}
		seen[recordID] = true
		projects = append(projects, dailyPhotoProject{Name: name, Record: recordID, Photos: photos})
	}

	singleRows, err := a.DB.Query(`
		SELECT id, content FROM police_style_records_single_subrecords
		WHERE submit_date >= ? AND submit_date < ?
		ORDER BY submit_date, id`, dayStart, dayEnd)
	if err != nil {
		return nil, fmt.Errorf("读取常规扣分失败: %w", err)
	}
	defer singleRows.Close()
	for singleRows.Next() {
		var id, content string
		if err := singleRows.Scan(&id, &content); err != nil {
			return nil, err
		}
		appendProject(id, content)
	}
	if err := singleRows.Err(); err != nil {
		return nil, err
	}

	multiRows, err := a.DB.Query(`
		SELECT id, dorm_name, content FROM police_style_records_multi_subrecords
		WHERE submit_date >= ? AND submit_date < ?
		ORDER BY submit_date, id`, dayStart, dayEnd)
	if err != nil {
		return nil, fmt.Errorf("读取寝室整体差失败: %w", err)
	}
	defer multiRows.Close()
	multiIDs := make([]string, 0, 8)
	multiNames := map[string]string{}
	for multiRows.Next() {
		var id, dorm, content string
		if err := multiRows.Scan(&id, &dorm, &content); err != nil {
			return nil, err
		}
		name := strings.TrimSpace(dorm + " " + content)
		multiIDs = append(multiIDs, id)
		multiNames[id] = name
		appendProject(id, name)
	}
	if err := multiRows.Err(); err != nil {
		return nil, err
	}

	// 寝室整体差的子项也可能单独挂了照片
	for _, id := range multiIDs {
		subRows, err := a.DB.Query(`
			SELECT id, content FROM subrecords_for_police_style_records_multi_subrecords
			WHERE belongs_to = ? ORDER BY id`, id)
		if err != nil {
			continue
		}
		for subRows.Next() {
			var subID, content string
			if err := subRows.Scan(&subID, &content); err != nil {
				continue
			}
			appendProject(subID, strings.TrimSpace(content))
		}
		subRows.Close()
	}
	return projects, nil
}

// sanitizeDailyPhotoName 清掉 Windows 不允许的字符，并压掉多余空白。
func sanitizeDailyPhotoName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "未命名"
	}
	cleaned := strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '_'
		case '\r', '\n', '\t':
			return ' '
		}
		return r
	}, name)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	cleaned = strings.Trim(cleaned, " .")
	if cleaned == "" {
		return "未命名"
	}
	if len([]rune(cleaned)) > 60 {
		cleaned = string([]rune(cleaned)[:60])
	}
	return cleaned
}

// uniqueDailyPhotoName 处理同名项目（同一天可能有多条同内容的记录）。
func uniqueDailyPhotoName(base string, used map[string]bool) string {
	name := base
	for index := 2; used[strings.ToLower(name)]; index++ {
		name = fmt.Sprintf("%s-%d", base, index)
	}
	used[strings.ToLower(name)] = true
	return name
}
