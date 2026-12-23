package handlers

// 新系统「信网学院督察分队警务化管理系统」的抓取 → 转换 → 落库。
//
// 接口契约（只读探测所得，详见 .tmp_appeal/新系统接口清单.md）：
//
//	POST /api/auth/login   {"studentId","password"}            -> {"token","user"}
//	GET  /api/squads                                           -> [{"id","name",...}]
//	GET  /api/deductions?type=&startDate=&endDate=&page=&pageSize=&squadId=
//	                                                           -> {"items":[...],"total":N}
//	GET  /uploads/xxx.jpg                                      静态图片（只受 VPN 层保护）
//
// 与旧「素拓系统」的差别：新系统给 JSON + Bearer JWT，且记录带 type：
// dormitory(内务) / roll_call(队列) / life_order(生活秩序) / school_supervisor(校督)，
// 另可能有 appeal_adjust(复议调整)。四类里前三类与校督的字段略有不同
// （校督没有 timeSlot，可能带 remark/splitId；内务才有照片）。

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"PoliceStyleWorkspace/models"
)

const (
	xinwangTypeDormitory   = "dormitory"
	xinwangTypeRollCall    = "roll_call"
	xinwangTypeLifeOrder   = "life_order"
	xinwangTypeSchoolSuper = "school_supervisor"
	xinwangTypeAppealAdj   = "appeal_adjust"

	// 扣分内容里包含这些关键词的，落进「寝室整体差」表（母项）。默认来源按大队督察扣分处理，
	// 只有源记录本身是校督（type = school_supervisor）才按校督类型。
	xinwangWholeDormReason = "寝室整体不达标"
	xinwangWholeDormAlt    = "寝室整体差"

	// 单次抓取最多翻多少页（一天的数据远小于这个量）
	xinwangMaxPages = 10
)

// 督察检查页面的 4 类扣分（顺序与页面页签一致）
var xinwangInspectionTypes = []string{
	xinwangTypeDormitory,
	xinwangTypeRollCall,
	xinwangTypeLifeOrder,
	xinwangTypeSchoolSuper,
}

type xinwangRecord struct {
	ID string `json:"id"`
	// SplitID 是均分（拆分）操作的组标识：同一 splitId 的多条记录是同一条扣分的均分结果。
	SplitID       string   `json:"splitId"`
	Type          string   `json:"type"`
	Dedate        string   `json:"dedate"`
	TimeSlot      string   `json:"timeSlot"`
	SquadID       string   `json:"squadId"`
	SquadName     string   `json:"squadName"`
	DormRoom      string   `json:"dormRoom"`
	BedNumber     string   `json:"bedNumber"`
	StudentName   string   `json:"studentName"`
	StudentID     string   `json:"studentId"`
	StudentNumber string   `json:"studentNumber"`
	Reason        string   `json:"reason"`
	Score         float64  `json:"score"`
	Source        string   `json:"source"`
	Remark        string   `json:"remark"`
	PhotoURL      string   `json:"photoUrl"`
	PhotoURLs     []string `json:"photoUrls"`
	CreatedAt     string   `json:"createdAt"`
	AppealStatus  string   `json:"appealStatus"`
	CreatorName   string   `json:"creatorName"`
}

type xinwangSquad struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type xinwangLoginResult struct {
	Token string `json:"token"`
	User  struct {
		Name      string `json:"name"`
		Role      string `json:"role"`
		Status    string `json:"status"`
		StudentID string `json:"studentId"`
	} `json:"user"`
}

// xinwangRawDump 是落库后写进播报日志的原始记录快照（便于事后核对）。
type xinwangRawDump struct {
	Source   string          `json:"source"`
	Date     string          `json:"date"`
	SquadID  string          `json:"squad_id"`
	Total    int             `json:"total"`
	Persist  bool            `json:"persist"`
	Imported int             `json:"imported"`
	Skipped  int             `json:"skipped"`
	Photos   int             `json:"photos"`
	Errors   []string        `json:"errors,omitempty"`
	Records  []xinwangRecord `json:"records"`
	// Supplement 是回看窗口里「此前没播报过」的记录（补播用）。
	Supplement []xinwangRecord `json:"supplement,omitempty"`
}

// normalizeXinwangBase 取 scheme://host 作为接口根（去掉路径与结尾斜杠）。
func normalizeXinwangBase(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("服务器地址不能为空")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("服务器地址无效: %s", raw)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("服务器地址必须带 http(s):// 前缀: %s", raw)
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

// setXinwangHeaders 补齐新系统网关要求的基础请求头。
// 实测：缺少 Origin / Referer 时，即使 VPN 已登录，/api/auth/login 也会被
// 网关挡成 401「未登录」；补齐后即可正常返回 token。
func setXinwangHeaders(req *http.Request, token string) {
	origin := ""
	if req.URL != nil {
		origin = req.URL.Scheme + "://" + req.URL.Host
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/156.0.0.0 Safari/537.36")
	if origin != "" {
		req.Header.Set("Origin", origin)
		req.Header.Set("Referer", origin+"/")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func xinwangRequest(client *http.Client, method, target, token string, body []byte) ([]byte, error) {
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	setXinwangHeaders(req, token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("请求 %s 失败(%d): %s", target, resp.StatusCode, xinwangErrorMessage(data))
	}
	return data, nil
}

// xinwangErrorMessage 从统一错误体 {"error":{"message":...}} 里取提示。
func xinwangErrorMessage(body []byte) string {
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && payload.Error.Message != "" {
		return payload.Error.Message
	}
	text := strings.TrimSpace(string(body))
	if len(text) > 200 {
		text = text[:200]
	}
	return text
}

// xinwangWarmup 先向新系统打一个无副作用的 GET，用于建立 aTrust 网关的应用会话。
//
// 实测：对某个新系统地址的**第一个请求**会走
//
//	POST /api/auth/login -> 302 /controller/v1/public/verify -> 302 /api/auth/login?sdpAppCode=…
//
// 的握手流程，而 302 会把 POST 改写成 GET、丢掉请求体，于是登录接口收到一个 GET
// 就回 401「未登录」。先 GET 一次 /api/health 拿到 sdp_user_token，后续 POST 才会原样透传。
func xinwangWarmup(client *http.Client, base string) {
	req, err := http.NewRequest(http.MethodGet, base+"/api/health", nil)
	if err != nil {
		return
	}
	setXinwangHeaders(req, "")
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
}

func xinwangLogin(client *http.Client, base, studentID, password string) (string, error) {
	studentID = strings.TrimSpace(studentID)
	if studentID == "" || password == "" {
		return "", fmt.Errorf("未配置新系统的学号或密码")
	}
	// 必须先建立网关会话，否则下面的 POST 会被 302 改写成 GET
	xinwangWarmup(client, base)
	payload, err := json.Marshal(map[string]string{"studentId": studentID, "password": password})
	if err != nil {
		return "", err
	}
	data, err := xinwangRequest(client, http.MethodPost, base+"/api/auth/login", "", payload)
	if err != nil {
		return "", err
	}
	var result xinwangLoginResult
	if err := json.Unmarshal(data, &result); err != nil {
		return "", fmt.Errorf("解析登录响应失败: %w", err)
	}
	if strings.TrimSpace(result.Token) == "" {
		return "", fmt.Errorf("登录响应里没有 token")
	}
	if status := strings.TrimSpace(result.User.Status); status != "" && status != "approved" {
		return "", fmt.Errorf("账号状态为 %s，无法抓取（需队长审批通过）", status)
	}
	return result.Token, nil
}

// xinwangSquadID 用本地配置的区队名称去新系统里换 squadId。
func xinwangSquadID(client *http.Client, base, token, squadName string) (string, error) {
	data, err := xinwangRequest(client, http.MethodGet, base+"/api/squads", token, nil)
	if err != nil {
		return "", err
	}
	var squads []xinwangSquad
	if err := json.Unmarshal(data, &squads); err != nil {
		return "", fmt.Errorf("解析区队列表失败: %w", err)
	}
	wanted := strings.TrimSpace(squadName)
	for _, squad := range squads {
		if strings.TrimSpace(squad.Name) == wanted {
			return squad.ID, nil
		}
	}
	for _, squad := range squads {
		if strings.EqualFold(strings.TrimSpace(squad.Name), wanted) {
			return squad.ID, nil
		}
	}
	return "", fmt.Errorf("新系统里没有名为 %q 的区队（共 %d 个）", wanted, len(squads))
}

// xinwangFetchRecords 抓这一天 4 类扣分的全部记录。
func xinwangFetchRecords(client *http.Client, base, token, squadID, date string) ([]xinwangRecord, error) {
	all := make([]xinwangRecord, 0, 16)
	seen := map[string]struct{}{}
	for _, recordType := range xinwangInspectionTypes {
		page := 1
		fetched := 0
		total := -1
		for page <= xinwangMaxPages {
			query := url.Values{}
			query.Set("type", recordType)
			query.Set("startDate", date)
			query.Set("endDate", date)
			query.Set("page", strconv.Itoa(page))
			query.Set("pageSize", "200")
			query.Set("squadId", squadID)
			data, err := xinwangRequest(client, http.MethodGet, base+"/api/deductions?"+query.Encode(), token, nil)
			if err != nil {
				return nil, fmt.Errorf("%s 抓取失败: %w", recordType, err)
			}
			var result struct {
				Items []xinwangRecord `json:"items"`
				Total int             `json:"total"`
			}
			if err := json.Unmarshal(data, &result); err != nil {
				return nil, fmt.Errorf("%s 解析失败: %w", recordType, err)
			}
			total = result.Total
			for _, item := range result.Items {
				if item.ID == "" {
					continue
				}
				if _, dup := seen[item.ID]; dup {
					continue
				}
				seen[item.ID] = struct{}{}
				all = append(all, item)
			}
			fetched += len(result.Items)
			if len(result.Items) == 0 || fetched >= total {
				break
			}
			page++
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Dedate == all[j].Dedate {
			return all[i].CreatedAt < all[j].CreatedAt
		}
		return all[i].Dedate < all[j].Dedate
	})
	return all, nil
}

// xinwangNoticeNature 把违纪通知单的 level/score 翻成页面上显示的性质文字。
// 前端映射：level == "major" → 大队通报批评，否则 → 轻微违纪通知单；
// 1 分的「学生处通报批评」在数据里同样是 major，所以再按分值兜一层。
func xinwangNoticeNature(level string, score float64) string {
	switch {
	case score >= 1:
		return "学生处通报批评"
	case strings.EqualFold(strings.TrimSpace(level), "major"):
		return "大队通报批评"
	case strings.EqualFold(strings.TrimSpace(level), "minor"):
		return "轻微违纪通知单"
	case score >= 0.5:
		return "大队通报批评"
	case score > 0:
		return "轻微违纪通知单"
	}
	return ""
}

// xinwangFetchDisciplineNotices 抓某个月的违纪通知单，返回「扣分记录 ID → 性质文字」。
// 接口：GET /api/discipline-notices?month=YYYY-MM（month 必填），
// 返回里 deductionId 与扣分记录的 id 一致，用它把性质挂到扣分项上。
func xinwangFetchDisciplineNotices(client *http.Client, base, token, month string) (map[string]string, error) {
	if strings.TrimSpace(month) == "" {
		return nil, nil
	}
	query := url.Values{}
	query.Set("month", month)
	data, err := xinwangRequest(client, http.MethodGet, base+"/api/discipline-notices?"+query.Encode(), token, nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		DeductionID string  `json:"deductionId"`
		Level       string  `json:"level"`
		Score       float64 `json:"score"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("解析违纪通知单失败: %w", err)
	}
	natures := make(map[string]string, len(rows))
	for _, row := range rows {
		id := strings.TrimSpace(row.DeductionID)
		if id == "" {
			continue
		}
		if nature := xinwangNoticeNature(row.Level, row.Score); nature != "" {
			natures[id] = nature
		}
	}
	return natures, nil
}

// xinwangRanking 是区队在本年级内的排名。
type xinwangRanking struct {
	Grade string
	Rank  int
	Total int
}

// note 生成放在记录表前面的那行备注；没有排名数据时返回空串。
// 输出格式：**排名：年级 名次 / 总数**，例如「**排名：24级 5 / 6**」。
func (r *xinwangRanking) note() string {
	if r == nil || r.Rank <= 0 {
		return ""
	}
	score := strconv.Itoa(r.Rank)
	if r.Total > 0 {
		score = fmt.Sprintf("%d / %d", r.Rank, r.Total)
	}
	if grade := strings.TrimSpace(r.Grade); grade != "" {
		return fmt.Sprintf("**排名：%s %s**", grade, score)
	}
	return fmt.Sprintf("**排名：%s**", score)
}

// xinwangSquadRanking 从排行榜接口取本区队在本年级内的名次。
// /api/ranking 返回每个区队一行，rank 是年级内排名（每个年级 1..N），
// 所以同年级的行数就是该年级的区队总数。找不到本区队时返回 (nil, nil)。
func xinwangSquadRanking(client *http.Client, base, token, squadID string) (*xinwangRanking, error) {
	data, err := xinwangRequest(client, http.MethodGet, base+"/api/ranking", token, nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		SquadID string `json:"squadId"`
		Grade   string `json:"grade"`
		Rank    int    `json:"rank"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("解析区队排行失败: %w", err)
	}
	for _, row := range rows {
		if row.SquadID != squadID {
			continue
		}
		grade := strings.TrimSpace(row.Grade)
		total := 0
		for _, other := range rows {
			if strings.TrimSpace(other.Grade) == grade {
				total++
			}
		}
		return &xinwangRanking{Grade: grade, Rank: row.Rank, Total: total}, nil
	}
	return nil, nil
}

// xinwangSubmitDate 用「扣分日期(dedate) + 记录创建时刻(createdAt)的时分秒」拼 submit_date。
// 注意：日期部分必须取 dedate —— 校督等记录经常在次日才录入，若直接拿 createdAt 的
// 本地日期，会把 11-09 的记录写到 11-10 甚至 11-11 去。
// createdAt 缺失或非法时退回当天 00:00:00，与 Excel 导入的口径一致。
func xinwangSubmitDate(rec xinwangRecord) string {
	date := strings.TrimSpace(rec.Dedate)
	if len(date) < 10 {
		return date
	}
	date = date[:10]
	created := strings.TrimSpace(rec.CreatedAt)
	if created == "" {
		return date + " 00:00:00"
	}
	parsed, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return date + " 00:00:00"
	}
	return date + " " + parsed.In(time.Local).Format("15:04:05")
}

// xinwangRecordName 未认定时写进「姓名」列的原文兜底：学生姓名 → 寝室号 → 区队名。
// 认定学生由 ownership 表表达，没有认定行时前端显示「未认定」。
func xinwangRecordName(rec xinwangRecord, squadName string) string {
	if name := strings.TrimSpace(rec.StudentName); name != "" {
		return name
	}
	if room := strings.TrimSpace(rec.DormRoom); room != "" {
		return room
	}
	if name := strings.TrimSpace(rec.SquadName); name != "" {
		return name
	}
	return squadName
}

// xinwangTimeSlotLabel 把 timeSlot 转成前端用的短标签。
func xinwangTimeSlotLabel(slot string) string {
	switch strings.TrimSpace(slot) {
	case "morning_formation_1":
		return "早一"
	case "morning_formation_2":
		return "早二"
	case "noon_formation":
		return "下午"
	case "evening", "evening_formation":
		return "晚上"
	}
	return ""
}

// xinwangContentForRecord 按类型拼「扣分项目」文本：
//
//	内务 / 队列 / 生活秩序：studentName + 时段词 + (dormRoom-bedNumber) + reason
//	校督：                studentName + reason + remark
//
// 各段取不到就跳过，不会留下多余分隔符。
func xinwangContentForRecord(rec xinwangRecord) string {
	parts := make([]string, 0, 5)
	if rec.Type == xinwangTypeSchoolSuper {
		parts = append(parts,
			strings.TrimSpace(rec.StudentName),
			strings.TrimSpace(rec.Reason),
			strings.TrimSpace(rec.Remark),
		)
	} else {
		parts = append(parts,
			strings.TrimSpace(rec.StudentName),
			xinwangTimeSlotLabel(rec.TimeSlot),
		)
		if room := strings.TrimSpace(rec.DormRoom); room != "" {
			if bed := strings.TrimSpace(rec.BedNumber); bed != "" {
				room += "-" + bed
			}
			parts = append(parts, room)
		}
		parts = append(parts, strings.TrimSpace(rec.Reason))
	}
	var builder strings.Builder
	for _, part := range parts {
		builder.WriteString(part)
	}
	return builder.String()
}

// xinwangIsWholeDormContent 判断扣分内容是否属于「寝室整体差」：
// 包含「寝室整体不达标」或「寝室整体差」任一关键词即可。
func xinwangIsWholeDormContent(content string) bool {
	return strings.Contains(content, xinwangWholeDormReason) || strings.Contains(content, xinwangWholeDormAlt)
}

// xinwangImportItem 是入库/播报的最小单位：普通记录一条一项；带 splitId 的均分记录
// 按 splitId 合并成一项（归责人员合并、分值合并，source_uuid 记 splitId）。
type xinwangImportItem struct {
	SourceUUID string
	IsSplit    bool
	Records    []xinwangRecord
}

// xinwangGroupImportItems 把抓到的记录按 splitId 分组：带 splitId 的记录合并成一项，
// 其余每条单独一项。
func xinwangGroupImportItems(records []xinwangRecord) []xinwangImportItem {
	items := make([]xinwangImportItem, 0, len(records))
	index := map[string]int{}
	for _, rec := range records {
		splitID := strings.TrimSpace(rec.SplitID)
		if splitID == "" {
			items = append(items, xinwangImportItem{SourceUUID: rec.ID, Records: []xinwangRecord{rec}})
			continue
		}
		if at, ok := index[splitID]; ok {
			items[at].Records = append(items[at].Records, rec)
			continue
		}
		index[splitID] = len(items)
		items = append(items, xinwangImportItem{SourceUUID: splitID, IsSplit: true, Records: []xinwangRecord{rec}})
	}
	return items
}

// xinwangMergeSplitRecords 把同一 splitId 的多条均分记录合并成一条：
// 归责学生合并、分值合并（申诉通过的按 0 分计）、扣分内容取公共原因，
// source_uuid 记 splitId。
func (a *App) xinwangMergeSplitRecords(recs []xinwangRecord, cache map[string]xinwangStudent, natures map[string]string, squadName string) (models.DeductionRecord, []string, string) {
	first := recs[0]
	content := strings.TrimSpace(first.Reason)
	if content == "" {
		base := first
		base.StudentName, base.BedNumber = "", ""
		content = xinwangContentForRecord(base)
	}
	// 性质：先看 splitId，再看各子记录 id
	nature := strings.TrimSpace(natures[strings.TrimSpace(first.SplitID)])
	if nature == "" {
		for _, rec := range recs {
			if n := strings.TrimSpace(natures[rec.ID]); n != "" {
				nature = n
				break
			}
		}
	}
	if nature != "" && content != "" {
		content += "(" + nature + ")"
	}
	seenStudent := map[string]bool{}
	seenName := map[string]bool{}
	var studentIDs, names []string
	score := 0.0
	for _, rec := range recs {
		ids, name := a.xinwangResolveStudent(cache, rec)
		if name == "" {
			name = xinwangRecordName(rec, squadName)
		}
		if name != "" && !seenName[name] {
			seenName[name] = true
			names = append(names, name)
		}
		for _, id := range ids {
			if !seenStudent[id] {
				seenStudent[id] = true
				studentIDs = append(studentIDs, id)
			}
		}
		if !strings.EqualFold(strings.TrimSpace(rec.AppealStatus), "passed") {
			score += rec.Score
		}
	}
	draft := models.DeductionRecord{
		SubmitDate:        xinwangSubmitDate(first),
		StudentID:         strings.Join(studentIDs, ","),
		StudentName:       strings.Join(names, ","),
		Content:           content,
		Score:             roundScore(score),
		IncludeWeekly:     true,
		SchoolSupervision: first.Type == xinwangTypeSchoolSuper,
		SourceUUID:        strings.TrimSpace(first.SplitID),
	}
	return draft, studentIDs, content
}

// xinwangFindSplitExisting：均分记录入库判重 —— 先看 splitId，再看各子记录的 id。
func (a *App) xinwangFindSplitExisting(splitID string, recs []xinwangRecord) (string, bool) {
	lookup := func(uuid string) (string, bool) {
		uuid = strings.TrimSpace(uuid)
		if uuid == "" {
			return "", false
		}
		if id, ok, err := models.FindDeductionRecordIDBySourceUUID(a.DB, uuid); err == nil && ok {
			return id, true
		}
		if id, ok, err := models.FindMultiDeductionIDBySourceUUID(a.DB, uuid); err == nil && ok {
			return id, true
		}
		return "", false
	}
	if id, ok := lookup(splitID); ok {
		return id, true
	}
	for _, rec := range recs {
		if id, ok := lookup(rec.ID); ok {
			return id, true
		}
	}
	return "", false
}

// xinwangMergePhotos 合并一组记录的照片地址（去重）。
func xinwangMergePhotos(recs []xinwangRecord) xinwangRecord {
	out := xinwangRecord{}
	seen := map[string]bool{}
	for _, rec := range recs {
		urls := append([]string{}, rec.PhotoURLs...)
		if u := strings.TrimSpace(rec.PhotoURL); u != "" {
			urls = append(urls, u)
		}
		for _, u := range urls {
			u = strings.TrimSpace(u)
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			out.PhotoURLs = append(out.PhotoURLs, u)
		}
	}
	return out
}

func (a *App) xinwangImport(client *http.Client, base, token string, records []xinwangRecord, squadName string, natures map[string]string, persist bool) (int, int, int, []dailyReportRecord, []string) {
	imported, skipped, photos := 0, 0, 0
	reportRecords := make([]dailyReportRecord, 0, len(records))
	var problems []string

	cache := map[string]xinwangStudent{}

	// addReport 把一条记录写进播报。notStored=true 表示这条没有对应的本地记录
	// （自动入库关闭 / 申诉已通过 / 复议调整 / 落库失败），ID 列会标注「未入库」。
	addReport := func(id, date, names, description string, score float64, notStored bool) {
		if notStored {
			id += "（未入库）"
		}
		reportRecords = append(reportRecords, dailyReportRecord{
			ID:          id,
			Date:        date,
			Names:       names,
			Description: description,
			Points:      strconv.FormatFloat(score, 'f', -1, 64),
		})
	}

	for _, item := range xinwangGroupImportItems(records) {
		if item.IsSplit {
			recs := item.Records
			first := recs[0]
			date := strings.TrimSpace(first.Dedate)
			merged, studentIDs, content := a.xinwangMergeSplitRecords(recs, cache, natures, squadName)
			recordID := models.DeductionRecordID(merged)
			notStored := false
			switch {
			case content == "":
				skipped++
				notStored = true
			case first.Type == xinwangTypeAppealAdj:
				skipped++
				notStored = true
			case !persist:
				skipped++
				notStored = true
			default:
				// 先看 splitId，再看各子记录 id
				if existingID, found := a.xinwangFindSplitExisting(item.SourceUUID, recs); found {
					skipped++
					recordID = existingID
					break
				}
				if _, err := models.CreateDeductionRecordWithOwnership(a.DB, merged, studentIDs); err != nil {
					skipped++
					if strings.Contains(err.Error(), "已存在") {
						break
					}
					problems = append(problems, "均分记录落库失败: "+err.Error())
					notStored = true
					break
				}
				imported++
				photos += a.xinwangSavePhotosForRecord(client, base, token, recordID, xinwangMergePhotos(recs), &problems)
			}
			addReport(recordID, date, merged.StudentName, content, merged.Score, notStored)
			continue
		}
		rec := item.Records[0]
		date := strings.TrimSpace(rec.Dedate)
		content := xinwangContentForRecord(rec)
		// 违纪通知单里有的扣分项，在内容结尾补上性质，例如
		// 「规定时间外违规使用电子产品(大队通报批评)」；没有通知单的保持原样。
		if nature := strings.TrimSpace(natures[rec.ID]); nature != "" && content != "" {
			content += "(" + nature + ")"
		}
		submitDate := xinwangSubmitDate(rec)

		// 申诉已通过的记录照样入库，只是扣分记 0
		recordScore := rec.Score
		if strings.EqualFold(strings.TrimSpace(rec.AppealStatus), "passed") {
			recordScore = 0
		}

		// 扣分内容包含「寝室整体不达标」/「寝室整体差」→ 寝室整体差（母项内容就是扣分内容，不建子项）。
		// 不再限定校督类型：默认按大队督察扣分，只有源记录本身是校督才按校督类型。
		if xinwangIsWholeDormContent(content) {
			room := strings.TrimSpace(rec.DormRoom)
			reportID := models.MultiDeductionRecordID(models.MultiDeductionRecord{SubmitDate: submitDate, DormName: room, Content: content, Score: recordScore, SchoolSupervision: rec.Type == xinwangTypeSchoolSuper})
			if !persist {
				skipped++
				addReport(reportID, date, room, content, recordScore, true)
				continue
			}
			recordID, already, err := a.xinwangSaveWholeDorm(rec, submitDate, content)
			switch {
			case err != nil:
				problems = append(problems, "寝室整体差落库失败: "+err.Error())
				skipped++
				addReport(reportID, date, room, content, recordScore, true)
				continue
			case already:
				skipped++
			default:
				imported++
				photos += a.xinwangSavePhotosForRecord(client, base, token, recordID, rec, &problems)
			}
			addReport(recordID, date, room, content, recordScore, false)
			continue
		}

		// 其余是常规扣分：学号能查到就自动认定单人，否则按未认定入库
		studentIDs, studentName := a.xinwangResolveStudent(cache, rec)
		if studentName == "" {
			studentName = xinwangRecordName(rec, squadName)
		}
		draft := models.DeductionRecord{
			SubmitDate:        submitDate,
			StudentID:         strings.Join(studentIDs, ","),
			StudentName:       studentName,
			Content:           content,
			Score:             recordScore,
			IncludeWeekly:     true,
			SchoolSupervision: rec.Type == xinwangTypeSchoolSuper,
			// 源系统记录 UUID，用于把本地记录和源系统记录对上（更新/去重用）
			SourceUUID: rec.ID,
		}
		// 与入库时同一算法，保证播报里的 ID 就是库里的 ID
		recordID := models.DeductionRecordID(draft)

		notStored := false
		switch {
		case content == "":
			skipped++
			notStored = true
		case rec.Type == xinwangTypeAppealAdj:
			skipped++
			notStored = true
		case !persist:
			skipped++
			notStored = true
		default:
			// 先按源记录 UUID 判重（常规 / 整体差两个表都查）：同一个源记录只会入库一次，
			// 即使以后源系统改了内容、分数、姓名，也不会再插一条。
			if existingID, found, err := models.FindDeductionRecordIDBySourceUUID(a.DB, rec.ID); err == nil && found {
				skipped++
				recordID = existingID
				break
			} else if existingID, found, err := models.FindMultiDeductionIDBySourceUUID(a.DB, rec.ID); err == nil && found {
				skipped++
				recordID = existingID
				break
			}
			if _, err := models.CreateDeductionRecordWithOwnership(a.DB, draft, studentIDs); err != nil {
				skipped++
				if strings.Contains(err.Error(), "已存在") {
					break // 已入库（重复抓取），有对应的本地记录
				}
				problems = append(problems, "常规扣分落库失败: "+err.Error())
				notStored = true
				break
			}
			imported++
			photos += a.xinwangSavePhotosForRecord(client, base, token, recordID, rec, &problems)
		}
		addReport(recordID, date, studentName, content, recordScore, notStored)
	}
	return imported, skipped, photos, reportRecords, problems
}

// xinwangStudent 是学号映射到的本地学生。
type xinwangStudent struct {
	ID   string
	Name string
}

// xinwangResolveStudent 把新系统的学号（studentNumber）映射成本地学生的 ID 与姓名。
func (a *App) xinwangResolveStudent(cache map[string]xinwangStudent, rec xinwangRecord) ([]string, string) {
	number := strings.TrimSpace(rec.StudentNumber)
	if number == "" {
		return nil, ""
	}
	if cached, ok := cache[number]; ok {
		if cached.ID == "" {
			return nil, ""
		}
		return []string{cached.ID}, cached.Name
	}
	var student xinwangStudent
	if err := a.DB.QueryRow(`SELECT id, stu_name FROM students WHERE id = ?`, number).Scan(&student.ID, &student.Name); err != nil {
		cache[number] = xinwangStudent{}
		return nil, ""
	}
	cache[number] = student
	return []string{student.ID}, student.Name
}

func (a *App) xinwangSaveWholeDorm(rec xinwangRecord, submitDate, content string) (id string, already bool, err error) {
	dormName := strings.TrimSpace(rec.DormRoom)
	if dormName == "" {
		return "", false, fmt.Errorf("记录 %s 缺少寝室号", rec.ID)
	}
	// 先按源记录 UUID 判重：同一条源记录（内容/分数变了也一样）只入库一次
	if existingID, found, err := models.FindMultiDeductionIDBySourceUUID(a.DB, rec.ID); err != nil {
		return "", false, err
	} else if found {
		return existingID, true, nil
	}
	// 申诉已通过的记录照样入库，只是扣分记 0
	score := rec.Score
	if strings.EqualFold(strings.TrimSpace(rec.AppealStatus), "passed") {
		score = 0
	}
	mother, err := models.CreateMultiDeductionRecord(a.DB, models.MultiDeductionRecord{
		SubmitDate:        submitDate,
		DormName:          dormName,
		Content:           content,
		Score:             score,
		SchoolSupervision: rec.Type == xinwangTypeSchoolSuper,
		SourceUUID:        rec.ID,
	})
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint") {
			existing := models.MultiDeductionRecordID(models.MultiDeductionRecord{
				SubmitDate:        submitDate,
				DormName:          dormName,
				Content:           content,
				Score:             score,
				SchoolSupervision: rec.Type == xinwangTypeSchoolSuper,
			})
			return existing, true, nil
		}
		return "", false, err
	}
	return mother.ID, false, nil
}

// xinwangSavePhotosForRecord 把该记录的照片下载到本地的「扣分照片」。
func (a *App) xinwangSavePhotosForRecord(client *http.Client, base, token, recordID string, rec xinwangRecord, problems *[]string) int {
	urls := make([]string, 0, len(rec.PhotoURLs)+1)
	urls = append(urls, rec.PhotoURLs...)
	if strings.TrimSpace(rec.PhotoURL) != "" {
		urls = append(urls, rec.PhotoURL)
	}
	if len(urls) == 0 {
		return 0
	}
	store := a.appealStore()
	saved := 0
	seen := map[string]struct{}{}
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if _, dup := seen[raw]; dup {
			continue
		}
		seen[raw] = struct{}{}

		data, ext, err := xinwangDownloadPhoto(client, base, token, raw)
		if err != nil {
			*problems = append(*problems, fmt.Sprintf("照片 %s 下载失败: %v", raw, err))
			continue
		}
		name := nowHexStr() + "_" + randHex(6) + ext
		dir, path, err := safeAppealPhotoPath(a.ConfigDir, recordID, name)
		if err != nil {
			*problems = append(*problems, "照片路径无效: "+err.Error())
			continue
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			*problems = append(*problems, "创建照片目录失败: "+err.Error())
			continue
		}
		if err := os.WriteFile(path, data, 0644); err != nil {
			*problems = append(*problems, "保存照片失败: "+err.Error())
			continue
		}
		if err := store.updateRecord(recordID, func(r *appealRecord) bool {
			r.DdPhotos = append(r.DdPhotos, name)
			return true
		}); err != nil {
			_ = os.Remove(path)
			*problems = append(*problems, "写入扣分照片配置失败: "+err.Error())
			continue
		}
		saved++
	}
	return saved
}

// xinwangDownloadPhoto 取一张 /uploads 下的照片。
// 注意新系统的 SPA 兜底会把不存在的路径也返回 200 + text/html，必须校验 Content-Type。
func xinwangDownloadPhoto(client *http.Client, base, token, photoPath string) ([]byte, string, error) {
	if !strings.HasPrefix(photoPath, "/uploads/") {
		return nil, "", fmt.Errorf("不是 /uploads 下的图片: %s", photoPath)
	}
	req, err := http.NewRequest(http.MethodGet, base+photoPath, nil)
	if err != nil {
		return nil, "", err
	}
	setXinwangHeaders(req, token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(contentType, "image/") {
		return nil, "", fmt.Errorf("返回的不是图片（Content-Type: %s）", contentType)
	}
	ext, err := detectAppealImageExt(data)
	if err != nil {
		return nil, "", err
	}
	return data, ext, nil
}

// fetchXinwangDailyReport 抓取「信网学院督察分队警务化管理系统」当天的记录：
// 登录 → 用本地区队名换 squadId → 抓 4 类扣分 → 直接落库（含照片）→ 生成播报正文。
// xinwangLookbackDates 返回回看窗口的日期（首尾都含）：
// 从「上一周的边界日」到「昨天」。边界取「每周管理设置」里的星期几；
// 例：边界为周五、今天周三 → 上周五 ~ 本周二；今天正好是边界日 → 上周五 ~ 昨天。
func (a *App) xinwangLookbackDates(today time.Time) []string {
	yesterday := today.AddDate(0, 0, -1)
	boundary := a.loadWeekBoundary()
	cursor := yesterday
	for i := 0; i < 7; i++ {
		if int(cursor.Weekday()) == boundary.Weekday {
			break
		}
		cursor = cursor.AddDate(0, 0, -1)
	}
	dates := make([]string, 0, 7)
	for d := cursor; !d.After(yesterday); d = d.AddDate(0, 0, 1) {
		dates = append(dates, d.Format("2006-01-02"))
	}
	return dates
}

// xinwangReportedIDs 收集播报日志里已经播报过的记录 ID（新系统记录的 UUID）。
// 数据来自 daily_report_cache.response_raw（daily_report_log 引用的原始抓取数据）。
func (a *App) xinwangReportedIDs() map[string]bool {
	ids := map[string]bool{}
	rows, err := a.DB.Query(`SELECT response_raw FROM daily_report_cache`)
	if err != nil {
		log.Printf("[每日播报] 读取播报日志原始数据失败: %v", err)
		return ids
	}
	defer rows.Close()
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil || !raw.Valid || strings.TrimSpace(raw.String) == "" {
			continue
		}
		var dump struct {
			Source  string `json:"source"`
			Records []struct {
				ID      string `json:"id"`
				SplitID string `json:"splitId"`
			} `json:"records"`
			Supplement []struct {
				ID      string `json:"id"`
				SplitID string `json:"splitId"`
			} `json:"supplement"`
		}
		if json.Unmarshal([]byte(raw.String), &dump) != nil || dump.Source != "xinwang" {
			continue
		}
		for _, r := range dump.Records {
			if r.ID != "" {
				ids[r.ID] = true
			}
			if sid := strings.TrimSpace(r.SplitID); sid != "" {
				ids[sid] = true
			}
		}
		for _, r := range dump.Supplement {
			if r.ID != "" {
				ids[r.ID] = true
			}
			if sid := strings.TrimSpace(r.SplitID); sid != "" {
				ids[sid] = true
			}
		}
	}
	return ids
}

// xinwangFetchSupplement 抓回看窗口（上一周边界日 ~ 昨天）内的记录，
// 只留下「此前没播报过」的——即后来新增/补录的增量。
func (a *App) xinwangFetchSupplement(client *http.Client, base, token, squadID string, today time.Time) ([]xinwangRecord, []string) {
	reported := a.xinwangReportedIDs()
	records := make([]xinwangRecord, 0)
	var problems []string
	for _, date := range a.xinwangLookbackDates(today) {
		dayRecords, err := xinwangFetchRecords(client, base, token, squadID, date)
		if err != nil {
			problems = append(problems, fmt.Sprintf("回看 %s 抓取失败: %v", date, err))
			continue
		}
		// 按 splitId 分组：均分组要整组判断、整组补（合并入库需要全部子记录）
		groups := map[string][]xinwangRecord{}
		order := make([]string, 0, len(dayRecords))
		for _, rec := range dayRecords {
			key := "id:" + rec.ID
			if sid := strings.TrimSpace(rec.SplitID); sid != "" {
				key = "split:" + sid
			}
			if _, ok := groups[key]; !ok {
				order = append(order, key)
			}
			groups[key] = append(groups[key], rec)
		}
		for _, key := range order {
			g := groups[key]
			if sid := strings.TrimPrefix(key, "split:"); sid != key {
				// 先看 splitId
				if reported[sid] {
					continue
				}
				// 没有 splitId 记录的历史日志：子记录 id 全部播报过也算已播报
				allReported := true
				for _, r := range g {
					if r.ID == "" || !reported[r.ID] {
						allReported = false
						break
					}
				}
				if allReported {
					continue
				}
				records = append(records, g...)
				reported[sid] = true
				for _, r := range g {
					if r.ID != "" {
						reported[r.ID] = true
					}
				}
				continue
			}
			rec := g[0]
			if rec.ID == "" || reported[rec.ID] {
				continue
			}
			reported[rec.ID] = true
			records = append(records, rec)
		}
	}
	sort.SliceStable(records, func(i, j int) bool {
		if records[i].Dedate == records[j].Dedate {
			return records[i].CreatedAt < records[j].CreatedAt
		}
		return records[i].Dedate < records[j].Dedate
	})
	return records, problems
}
func (a *App) fetchXinwangDailyReport(client *http.Client, config *models.DailyReportConfig, today string) (string, string, string, []string) {
	base, err := normalizeXinwangBase(config.PoliceURL)
	if err != nil {
		return "新系统地址错误", err.Error(), "", nil
	}
	token, err := xinwangLogin(client, base, config.UsernamePolice, config.PasswordPolice)
	if err != nil {
		return "新系统登录失败", err.Error(), "", nil
	}
	reportDate, err := parseReportDate(today)
	if err != nil {
		return "新系统日期无效", err.Error(), "", nil
	}
	date := reportDate.Format("2006-01-02")

	squadName, err := models.GetSquadName(a.DB)
	if err != nil {
		return "新系统区队读取失败", err.Error(), "", nil
	}
	squadName = strings.TrimSpace(squadName)
	if squadName == "" {
		return "新系统区队未配置", "未配置区队名称，请先在「工作台 → 区队」中设置", "", nil
	}
	squadID, err := xinwangSquadID(client, base, token, squadName)
	if err != nil {
		return "新系统区队匹配失败", err.Error(), "", nil
	}

	records, err := xinwangFetchRecords(client, base, token, squadID, date)
	if err != nil {
		return "新系统扣分抓取失败", err.Error(), "", nil
	}

	// 区队年级排名（取不到就不显示，不影响播报）
	ranking, rankErr := xinwangSquadRanking(client, base, token, squadID)

	// 回看窗口：从上一周的边界日到昨天。窗口里的记录与播报日志比对，多出来的就是增量（补播 + 落库）。
	lookbackDates := a.xinwangLookbackDates(reportDate)

	// 违纪通知单：给命中的扣分项在内容结尾补上性质。
	// 报告月和回看窗口跨到的月份都要抓，否则跨月的补录项拿不到性质。
	noticeMonths := map[string]bool{reportDate.Format("2006-01"): true}
	for _, d := range lookbackDates {
		noticeMonths[d[:7]] = true
	}
	natures := map[string]string{}
	var noticeErr error
	for month := range noticeMonths {
		monthNatures, err := xinwangFetchDisciplineNotices(client, base, token, month)
		if err != nil {
			noticeErr = err
			continue
		}
		for id, nature := range monthNatures {
			natures[id] = nature
		}
	}

	// 是否落库由「播报配置 → 自动入库」控制：关闭时只播报、不写库、不抓照片
	persist := config.AutoImport != 0
	imported, skipped, photos, reportRecords, problems := a.xinwangImport(client, base, token, records, squadName, natures, persist)
	if noticeErr != nil {
		problems = append(problems, "违纪通知单获取失败: "+noticeErr.Error())
	}
	if rankErr != nil {
		problems = append(problems, "区队排名获取失败: "+rankErr.Error())
	}

	// 回看窗口里的增量记录：同一套导入逻辑（受 auto_import 控制），单独成「补播」区。
	supplementRecords, supplementProblems := a.xinwangFetchSupplement(client, base, token, squadID, reportDate)
	problems = append(problems, supplementProblems...)
	sImported, sSkipped, sPhotos, supplementReport, sProblems := a.xinwangImport(client, base, token, supplementRecords, squadName, natures, persist)
	imported += sImported
	skipped += sSkipped
	photos += sPhotos
	problems = append(problems, sProblems...)

	dump := xinwangRawDump{
		Source:     "xinwang",
		Date:       date,
		SquadID:    squadID,
		Total:      len(records),
		Imported:   imported,
		Skipped:    skipped,
		Persist:    persist,
		Photos:     photos,
		Errors:     problems,
		Records:    records,
		Supplement: supplementRecords,
	}
	rawData, _ := json.Marshal(dump)

	content, atMobiles, err := a.formatDailyReportRecordsWithNote(today, reportRecords, ranking.note())
	if err != nil {
		return "播报格式化失败", err.Error(), string(rawData), nil
	}
	if len(supplementReport) > 0 {
		content += formatDailyReportSupplement(supplementReport)
	}
	return "成功", content, string(rawData), atMobiles
}

// formatDailyReportSupplement 生成追加在每日播报后面的「补播」区块（前几日新增记录）。
func formatDailyReportSupplement(records []dailyReportRecord) string {
	var b strings.Builder
	b.WriteString("\n\n**补播：前几日新增记录 ")
	b.WriteString(strconv.Itoa(len(records)))
	b.WriteString(" 条**\n\n")
	b.WriteString("| 记录ID | 日期 | 名字 | 扣分项目 | 分数 |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, record := range records {
		b.WriteString("| ")
		b.WriteString(markdownEscapeTableCell(record.ID))
		b.WriteString(" | ")
		b.WriteString(markdownEscapeTableCell(record.Date))
		b.WriteString(" | ")
		b.WriteString(markdownEscapeTableCell(record.Names))
		b.WriteString(" | ")
		b.WriteString(markdownEscapeTableCell(record.Description))
		b.WriteString(" | ")
		b.WriteString(markdownEscapeTableCell(record.Points))
		b.WriteString(" |\n")
	}
	return b.String()
}
