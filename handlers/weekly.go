package handlers

import (
	"fmt"
	"net/http"
	"time"

	"PoliceStyleWorkspace/models"
)

// weekBoundary 是「每周统计边界」解析后的形式：每周的星期几的几点几分。
type weekBoundary struct {
	Weekday int // 0=周日 … 6=周六（与 time.Weekday 一致）
	Hour    int
	Minute  int
}

// weekSegment 是一个统计周区间，Start 含、End 排他。
type weekSegment struct {
	Index int
	Start time.Time
	End   time.Time
}

func (s weekSegment) StartText() string { return s.Start.Format("2006-01-02") }

// EndText 返回该周覆盖到的最后一天（End 是下一边界，排他）。
// 边界精确到时刻时，若 End 落在某天中间（如 09-11 15:07），这一天也属于该周，所以要算进来。
func (s weekSegment) EndText() string {
	last := s.End.Add(-time.Second)
	if last.Before(s.Start) {
		return s.StartText()
	}
	return last.Format("2006-01-02")
}

// weekBoundaryFromSetting 把库里的配置转成计算用的边界；非法值退回默认。
func weekBoundaryFromSetting(setting models.WeeklySetting) weekBoundary {
	hour, minute, ok := models.ParseClockTime(setting.ClockTime)
	if !ok {
		hour, minute = 0, 0
	}
	weekday := setting.Weekday
	if weekday < 0 || weekday > 6 {
		weekday = models.DefaultWeeklySetting.Weekday
	}
	return weekBoundary{Weekday: weekday, Hour: hour, Minute: minute}
}

func (a *App) loadWeekBoundary() weekBoundary {
	setting, err := models.GetWeeklySetting(a.DB)
	if err != nil {
		return weekBoundaryFromSetting(models.DefaultWeeklySetting)
	}
	return weekBoundaryFromSetting(setting)
}

// nextWeekBoundaryAfter 返回严格晚于 t 的第一个边界时刻。
func nextWeekBoundaryAfter(t time.Time, boundary weekBoundary) time.Time {
	cursor := time.Date(t.Year(), t.Month(), t.Day(), boundary.Hour, boundary.Minute, 0, 0, t.Location())
	for i := 0; i < 8; i++ {
		if int(cursor.Weekday()) == boundary.Weekday && cursor.After(t) {
			return cursor
		}
		cursor = cursor.AddDate(0, 0, 1)
	}
	return t.AddDate(0, 0, 7)
}

// weekSegments 按「每周几几点」把学期切成一串统计周。
//
// 第 1 周从学期开始日 00:00:00 起算，到第一个边界时刻为止（可能不足 7 天）；
// 之后每 7 天一个边界；最后一周截到学期结束。
func weekSegments(start, end time.Time, boundary weekBoundary) []weekSegment {
	segments := make([]weekSegment, 0, 24)
	cursor := start
	for cursor.Before(end) {
		next := cursor.AddDate(0, 0, 7)
		if len(segments) == 0 {
			next = nextWeekBoundaryAfter(cursor, boundary)
		}
		if !next.After(cursor) {
			next = cursor.AddDate(0, 0, 7)
		}
		if next.After(end) {
			next = end
		}
		segments = append(segments, weekSegment{Index: len(segments), Start: cursor, End: next})
		cursor = next
	}
	return segments
}

// weekProbe 把一个日期换算成判断归属用的时刻：取该日期上的边界时刻。
// 这样边界为「周一 08:00」时，周一这一整天算新一周。
func weekProbe(day time.Time, boundary weekBoundary) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), boundary.Hour, boundary.Minute, 0, 0, day.Location())
}

// weekIndexAt 返回 t 落在第几周（0 基），不在范围内返回 -1。
func weekIndexAt(segments []weekSegment, t time.Time) int {
	for _, segment := range segments {
		if !t.Before(segment.Start) && t.Before(segment.End) {
			return segment.Index
		}
	}
	return -1
}

// weekSegmentsForSemester 取某学期的周区间列表。
func (a *App) weekSegmentsForSemester(semester models.Semester) ([]weekSegment, time.Time, time.Time, bool) {
	start, end, ok := semesterRange(semester)
	if !ok {
		return nil, time.Time{}, time.Time{}, false
	}
	return weekSegments(start, end, a.loadWeekBoundary()), start, end, true
}

// weekSegmentByIndex 取某学期第 index 周（0 基）。
func (a *App) weekSegmentByIndex(semester models.Semester, index int) (weekSegment, time.Time, time.Time, bool) {
	segments, start, end, ok := a.weekSegmentsForSemester(semester)
	if !ok || index < 0 || index >= len(segments) {
		return weekSegment{}, start, end, false
	}
	return segments[index], start, end, true
}

// weekSegmentByDate 取某日期所在的周。
func (a *App) weekSegmentByDate(semester models.Semester, day time.Time) (weekSegment, []weekSegment, bool) {
	segments, _, _, ok := a.weekSegmentsForSemester(semester)
	if !ok {
		return weekSegment{}, nil, false
	}
	index := weekIndexAt(segments, weekProbe(day, a.loadWeekBoundary()))
	if index < 0 {
		return weekSegment{}, segments, false
	}
	return segments[index], segments, true
}

// dailyWeekFromSegment 把周区间转成前端用的 dailyWeek。
//
// dates 是该周**覆盖到的每一个日历日**：边界精确到时刻时，区间可能从某天的中间开始、
// 到某天的中间结束，这些被部分覆盖的日子同样要出一列，否则落在其中的记录会看不见，
// 导致「逐日合计 ≠ 周合计」。
func dailyWeekFromSegment(segment weekSegment) dailyWeek {
	dates := make([]string, 0, 8)
	last := segment.End.Add(-time.Second)
	day := time.Date(segment.Start.Year(), segment.Start.Month(), segment.Start.Day(), 0, 0, 0, 0, segment.Start.Location())
	for !day.After(last) {
		dates = append(dates, day.Format("2006-01-02"))
		day = day.AddDate(0, 0, 1)
	}
	return dailyWeek{Index: segment.Index, Start: segment.StartText(), End: segment.EndText(), Dates: dates}
}

// ── 接口 ────────────────────────────────────────────────────────────────────

// WeeklySetting 返回当前「每周统计边界」配置。
func (a *App) WeeklySetting(w http.ResponseWriter, r *http.Request) {
	setting, err := models.GetWeeklySetting(a.DB)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hour, minute, _ := models.ParseClockTime(setting.ClockTime)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"setting":      setting,
		"weekday":      setting.Weekday,
		"clock_time":   setting.ClockTime,
		"weekday_text": models.WeekdayText(setting.Weekday),
		"hour":         hour,
		"minute":       minute,
		"description":  fmt.Sprintf("每周%s %s 起算", models.WeekdayText(setting.Weekday), setting.ClockTime),
	})
}

// SaveWeeklySetting 保存「每周统计边界」配置。
func (a *App) SaveWeeklySetting(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Weekday   int    `json:"weekday"`
		ClockTime string `json:"clock_time"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	setting, err := models.SaveWeeklySetting(a.DB, req.Weekday, req.ClockTime)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"setting":      setting,
		"weekday_text": models.WeekdayText(setting.Weekday),
		"description":  fmt.Sprintf("每周%s %s 起算", models.WeekdayText(setting.Weekday), setting.ClockTime),
	})
}
