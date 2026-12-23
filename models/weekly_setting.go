package models

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// WeeklySetting 是「每周统计边界」：统计周从每周的哪个星期几的几点钟开始。
// 全局只有一份配置，长期保存在 weekly_settings 表里（多学期通用）。
type WeeklySetting struct {
	// Weekday 与 time.Weekday 一致：0=周日，1=周一 … 6=周六。
	Weekday int `json:"weekday"`
	// ClockTime 形如 "08:00"。
	ClockTime string `json:"clock_time"`
	UpdatedAt string `json:"updated_at"`
}

// DefaultWeeklySetting 是未配置时的边界：每周五 00:00，
// 与「学期起始日固定为周五、每 7 天一周」的历史口径一致。
var DefaultWeeklySetting = WeeklySetting{Weekday: 5, ClockTime: "00:00"}

func CreateWeeklySettingTable(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS weekly_settings (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		weekday INT NOT NULL DEFAULT 5,
		clock_time TEXT NOT NULL DEFAULT '00:00',
		updated_at TEXT NOT NULL DEFAULT ''
	)`)
	return err
}

// GetWeeklySetting 读取全局周边界配置；未配置过时返回默认值。
func GetWeeklySetting(db *sql.DB) (WeeklySetting, error) {
	setting := DefaultWeeklySetting
	err := db.QueryRow(`SELECT weekday, clock_time, updated_at FROM weekly_settings WHERE id = 1`).
		Scan(&setting.Weekday, &setting.ClockTime, &setting.UpdatedAt)
	if err == sql.ErrNoRows {
		return DefaultWeeklySetting, nil
	}
	if err != nil {
		return DefaultWeeklySetting, err
	}
	if setting.Weekday < 0 || setting.Weekday > 6 {
		setting.Weekday = DefaultWeeklySetting.Weekday
	}
	setting.ClockTime = NormalizeClockTime(setting.ClockTime)
	return setting, nil
}

// SaveWeeklySetting 写入（或覆盖）全局周边界配置。
func SaveWeeklySetting(db *sql.DB, weekday int, clockTime string) (WeeklySetting, error) {
	if weekday < 0 || weekday > 6 {
		return WeeklySetting{}, fmt.Errorf("星期取值无效")
	}
	clockTime = NormalizeClockTime(clockTime)
	if _, _, ok := ParseClockTime(clockTime); !ok {
		return WeeklySetting{}, fmt.Errorf("时间格式无效，应为 HH:MM")
	}
	updatedAt := time.Now().Format("2006-01-02 15:04:05")
	if _, err := db.Exec(`INSERT INTO weekly_settings (id, weekday, clock_time, updated_at) VALUES (1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET weekday = excluded.weekday, clock_time = excluded.clock_time, updated_at = excluded.updated_at`,
		weekday, clockTime, updatedAt); err != nil {
		return WeeklySetting{}, err
	}
	return WeeklySetting{Weekday: weekday, ClockTime: clockTime, UpdatedAt: updatedAt}, nil
}

// NormalizeClockTime 把 "8:0" / "08:00:00" / " 08:00 " 之类的输入规整成 "08:00"；
// 无法解析时原样返回（由调用方校验）。
func NormalizeClockTime(value string) string {
	hour, minute, ok := ParseClockTime(value)
	if !ok {
		return strings.TrimSpace(value)
	}
	return fmt.Sprintf("%02d:%02d", hour, minute)
}

// ParseClockTime 解析 "HH:MM" 或 "HH:MM:SS"。
func ParseClockTime(value string) (hour, minute int, ok bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, false
	}
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(parts[0], "%d", &hour); err != nil {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &minute); err != nil {
		return 0, 0, false
	}
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, 0, false
	}
	return hour, minute, true
}

// WeekdayText 把 0..6 转成「周日/周一/…/周六」。
func WeekdayText(weekday int) string {
	names := [...]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}
	if weekday < 0 || weekday >= len(names) {
		return ""
	}
	return names[weekday]
}
