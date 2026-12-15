package main

// 定时压测的排期与状态机。全是纯逻辑：不起引擎、不发网络请求，
// 所以在任何平台上都能跑（engine.go 的 syscall 差异不会进到这里）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixedStore(t *testing.T, now time.Time) *ScheduleStore {
	t.Helper()
	// etc 与 var 分开，和 main 里的接线一致（1.8.0 起按 fnOS 分工拆两处）。
	st := NewScheduleStore(t.TempDir(), t.TempDir())
	st.nowFn = func() time.Time { return now }
	return st
}

func mustSchedule(t *testing.T, st *ScheduleStore, in Schedule, hasEnabled bool) Schedule {
	t.Helper()
	got, err := st.Upsert(in, hasEnabled)
	if err != nil {
		t.Fatalf("保存定时任务失败: %v", err)
	}
	return got
}

func TestNextOccurrenceDaily(t *testing.T) {
	loc := time.Local
	// 2026-03-02 是周一
	sch := &Schedule{Repeat: "daily", StartAt: time.Date(2026, 2, 1, 9, 30, 0, 0, loc)}

	cases := []struct {
		name string
		from time.Time
		want time.Time
	}{
		{"当天还没到点", time.Date(2026, 3, 2, 8, 0, 0, 0, loc), time.Date(2026, 3, 2, 9, 30, 0, 0, loc)},
		{"当天已过点", time.Date(2026, 3, 2, 10, 0, 0, 0, loc), time.Date(2026, 3, 3, 9, 30, 0, 0, loc)},
		{"正好在点上要往后推", time.Date(2026, 3, 2, 9, 30, 0, 0, loc), time.Date(2026, 3, 3, 9, 30, 0, 0, loc)},
	}
	for _, c := range cases {
		if got := nextOccurrence(sch, c.from); !got.Equal(c.want) {
			t.Errorf("%s：期望 %s，实际 %s", c.name, c.want, got)
		}
	}
}

func TestNextOccurrenceWeekly(t *testing.T) {
	loc := time.Local
	// 周一与周三的 09:00；2026-03-03 是周二
	sch := &Schedule{
		Repeat:   "weekly",
		Weekdays: []int{1, 3},
		StartAt:  time.Date(2026, 2, 2, 9, 0, 0, 0, loc),
	}
	if got, want := nextOccurrence(sch, time.Date(2026, 3, 3, 12, 0, 0, 0, loc)), time.Date(2026, 3, 4, 9, 0, 0, 0, loc); !got.Equal(want) {
		t.Errorf("周二之后应是周三 09:00，实际 %s", got)
	}
	// 周三 10:00 已过点 → 下一个周一
	if got, want := nextOccurrence(sch, time.Date(2026, 3, 4, 10, 0, 0, 0, loc)), time.Date(2026, 3, 9, 9, 0, 0, 0, loc); !got.Equal(want) {
		t.Errorf("周三过点后应是下周一 09:00，实际 %s", got)
	}
	// 单次任务没有「下一次」
	once := &Schedule{Repeat: "once", StartAt: time.Date(2026, 3, 4, 9, 0, 0, 0, loc)}
	if got := nextOccurrence(once, time.Date(2026, 3, 1, 0, 0, 0, 0, loc)); !got.IsZero() {
		t.Errorf("单次任务不应有下一次，实际 %s", got)
	}
}

func TestUpsertRejectsPastOnceAndBadInput(t *testing.T) {
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)
	st := fixedStore(t, now)

	_, err := st.Upsert(Schedule{
		Name: "过期", Mode: "down", Repeat: "once",
		StartAt: now.Add(-time.Minute), Enabled: true,
	}, true)
	if err == nil {
		t.Fatal("开始时间已过的单次任务应被拒绝")
	}

	// 停用状态下的过去时间允许保存（只是不会触发）
	if _, err := st.Upsert(Schedule{
		Name: "已停用", Mode: "down", Repeat: "once",
		StartAt: now.Add(-time.Hour), Enabled: false,
	}, true); err != nil {
		t.Fatalf("停用任务不应因开始时间过期被拒绝: %v", err)
	}

	for _, bad := range []Schedule{
		{Name: "方向错", Mode: "sideways", Repeat: "once", StartAt: now.Add(time.Hour), Enabled: true},
		{Name: "重复错", Mode: "down", Repeat: "hourly", StartAt: now.Add(time.Hour), Enabled: true},
		{Name: "星期错", Mode: "down", Repeat: "weekly", Weekdays: []int{0}, StartAt: now.Add(time.Hour), Enabled: true},
		{Name: "并发越界", Mode: "down", Repeat: "once", Concurrency: maxConcurrency + 1, StartAt: now.Add(time.Hour), Enabled: true},
		{Name: "缺少时间", Mode: "down", Repeat: "once", Enabled: true},
		{Name: strings.Repeat("长", maxScheduleName+1), Mode: "down", Repeat: "once", StartAt: now.Add(time.Hour), Enabled: true},
	} {
		if _, err := st.Upsert(bad, true); err == nil {
			t.Errorf("%q 应被拒绝", bad.Name)
		}
	}
}

func TestUpsertDefaultsAndEmptyRunsArray(t *testing.T) {
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)
	st := fixedStore(t, now)

	sch := mustSchedule(t, st, Schedule{Repeat: "daily", StartAt: now.Add(2 * time.Hour)}, false)
	if !sch.Enabled {
		t.Error("未传 enabled 的新任务应默认启用")
	}
	if sch.Name != "定时任务" {
		t.Errorf("空名称应回落到「定时任务」，实际 %q", sch.Name)
	}
	if sch.Mode != "both" {
		t.Errorf("空方向应回落到 both，实际 %q", sch.Mode)
	}
	// runs 必须是数组而不是 null：前端直接 .length
	raw, err := json.Marshal(sch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"runs":[]`) {
		t.Errorf("runs 应序列化为空数组，实际 %s", raw)
	}
}

func TestDueBeginRunFinish(t *testing.T) {
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)
	st := fixedStore(t, now)

	sch := mustSchedule(t, st, Schedule{
		Name: "每日巡检", Mode: "down", Repeat: "daily",
		StartAt: now.Add(2 * time.Hour), DurationSec: 30, Concurrency: 4,
	}, false)
	if !sch.NextRun.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("nextRun 应是今天 12:00，实际 %s", sch.NextRun)
	}
	if got := st.Due(now.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("未到点不应出现在 Due 里，实际 %d 条", len(got))
	}

	slot := now.Add(2 * time.Hour)
	due := st.Due(slot)
	if len(due) != 1 || !due[0].NextRun.Equal(slot) {
		t.Fatalf("到点应返回 1 条，实际 %+v", due)
	}

	job, err := st.BeginRun(sch.ID, slot)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if last := job.Runs[len(job.Runs)-1]; last.Status != runRunning || !last.At.Equal(slot) {
		t.Fatalf("应记一条 running，实际 %+v", last)
	}
	// 先推进再执行：同一时刻不会被第二次取到
	if got := st.Due(slot); len(got) != 0 {
		t.Fatalf("推进后不应再次到点，实际 %d 条", len(got))
	}
	if want := time.Date(2026, 3, 3, 12, 0, 0, 0, time.Local); !job.NextRun.Equal(want) {
		t.Fatalf("每日任务应推到明天 12:00，实际 %s", job.NextRun)
	}

	if err := st.FinishRun(sch.ID, slot, ScheduleRun{
		Status: runDone, DurationSec: 29.8, AvgDown: 1234, RecvTotal: 9999,
	}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	got := st.List()[0]
	if len(got.Runs) != 1 {
		t.Fatalf("结果应就地替换而不是追加，实际 %d 条", len(got.Runs))
	}
	if got.Runs[0].Status != runDone || got.Runs[0].AvgDown != 1234 {
		t.Fatalf("结果没有写回，实际 %+v", got.Runs[0])
	}
}

func TestOnceTaskDisablesAfterRun(t *testing.T) {
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)
	st := fixedStore(t, now)

	sch := mustSchedule(t, st, Schedule{
		Name: "一次", Mode: "down", Repeat: "once", StartAt: now.Add(time.Hour),
	}, false)
	job, err := st.BeginRun(sch.ID, sch.NextRun)
	if err != nil {
		t.Fatal(err)
	}
	if job.Enabled {
		t.Error("单次任务执行后应自动停用")
	}
	if !job.NextRun.IsZero() {
		t.Errorf("单次任务执行后不应再有排期，实际 %s", job.NextRun)
	}
}

func TestSkippedAdvancesSchedule(t *testing.T) {
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)
	st := fixedStore(t, now)

	sch := mustSchedule(t, st, Schedule{
		Name: "每天", Mode: "down", Repeat: "daily", StartAt: now.Add(time.Hour),
	}, false)
	slot := sch.NextRun
	if err := st.MarkSkipped(sch.ID, slot, runSkipped, "已有任务在运行，本次跳过"); err != nil {
		t.Fatal(err)
	}
	got := st.List()[0]
	if got.Runs[0].Status != runSkipped {
		t.Errorf("应记一次 skipped，实际 %+v", got.Runs[0])
	}
	if want := time.Date(2026, 3, 3, 11, 0, 0, 0, time.Local); !got.NextRun.Equal(want) {
		t.Errorf("跳过后也应推进排期，期望 %s，实际 %s", want, got.NextRun)
	}
	if !got.Enabled {
		t.Error("每天任务跳过一次后仍应保持启用")
	}
}

func TestLoadMarksInterruptedAndKeepsEnabled(t *testing.T) {
	etc := t.TempDir()
	vr := t.TempDir()
	now := time.Now()

	defs := scheduleDoc{
		Format:  scheduleFormat,
		Version: scheduleVersion,
		Items: []Schedule{{
			ID: "sch_x", Name: "中断", Mode: "down", Repeat: "daily",
			StartAt: now.Add(time.Hour), Enabled: true,
		}},
	}
	writeJSONFile(t, filepath.Join(etc, "schedules.json"), defs)

	state := scheduleStateDoc{
		Format:  scheduleStateFormat,
		Version: scheduleVersion,
		Items: map[string]scheduleState{
			"sch_x": {Runs: []ScheduleRun{{At: now.Add(-time.Minute), Status: runRunning}}},
		},
	}
	writeJSONFile(t, filepath.Join(vr, "schedule-state.json"), state)

	st := NewScheduleStore(etc, vr)
	list := st.List()
	if len(list) != 1 {
		t.Fatalf("应读回 1 条，实际 %d", len(list))
	}
	if list[0].Runs[0].Status != runInterrupted {
		t.Errorf("残留的 running 应改写为 interrupted，实际 %q", list[0].Runs[0].Status)
	}
	if list[0].NextRun.IsZero() {
		t.Error("启用中的每日任务读回后应重新算出排期")
	}
}

// 定义与运行状态必须分文件：etc 只放用户定义，var 放 nextRun 与执行记录。
func TestDefinitionsAndStateSplit(t *testing.T) {
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)
	st := fixedStore(t, now)
	sch := mustSchedule(t, st, Schedule{
		Name: "每天", Mode: "down", Repeat: "daily", StartAt: now.Add(2 * time.Hour),
	}, false)
	if _, err := st.BeginRun(sch.ID, sch.NextRun); err != nil {
		t.Fatal(err)
	}

	defsRaw, err := os.ReadFile(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(defsRaw), "running") || strings.Contains(string(defsRaw), "nextRun") {
		t.Errorf("定义文件不应包含运行状态：\n%s", defsRaw)
	}
	stateRaw, err := os.ReadFile(st.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stateRaw), "running") || !strings.Contains(string(stateRaw), "nextRun") {
		t.Errorf("状态文件应包含 nextRun 与执行记录：\n%s", stateRaw)
	}
}

// 关机多日后开机：只记一条 missed，并把排期直接推到下一个未来时刻。
func TestMissedAdvancesPastNow(t *testing.T) {
	now := time.Date(2026, 3, 6, 10, 0, 0, 0, time.Local) // 周五
	st := fixedStore(t, now)
	sch := mustSchedule(t, st, Schedule{
		Name: "每天", Mode: "down", Repeat: "daily",
		StartAt: time.Date(2026, 3, 2, 9, 0, 0, 0, time.Local),
	}, false)

	slot := time.Date(2026, 3, 2, 9, 0, 0, 0, time.Local) // 四天前
	if err := st.MarkSkipped(sch.ID, slot, runMissed, "错过执行窗口"); err != nil {
		t.Fatal(err)
	}
	got := st.List()[0]
	if len(got.Runs) != 1 {
		t.Fatalf("只应记一条 missed，实际 %d 条", len(got.Runs))
	}
	want := time.Date(2026, 3, 7, 9, 0, 0, 0, time.Local) // 明天 09:00
	if !got.NextRun.Equal(want) {
		t.Errorf("排期应直接跳到 %s，实际 %s", want, got.NextRun)
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSetEnabledRecomputes(t *testing.T) {
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)
	st := fixedStore(t, now)

	sch := mustSchedule(t, st, Schedule{
		Name: "每天", Mode: "down", Repeat: "daily", StartAt: now.Add(2 * time.Hour), Enabled: false,
	}, true)
	if !sch.NextRun.IsZero() {
		t.Fatalf("停用任务不应有排期，实际 %s", sch.NextRun)
	}
	on, err := st.SetEnabled(sch.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !on.NextRun.Equal(now.Add(2 * time.Hour)) {
		t.Errorf("启用后应排出今天 12:00，实际 %s", on.NextRun)
	}
	off, err := st.SetEnabled(sch.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if off.Enabled || !off.NextRun.IsZero() {
		t.Errorf("停用后应清掉排期，实际 enabled=%v nextRun=%s", off.Enabled, off.NextRun)
	}
}

func TestDeleteAndLimit(t *testing.T) {
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.Local)
	st := fixedStore(t, now)

	sch := mustSchedule(t, st, Schedule{
		Name: "待删", Mode: "down", Repeat: "daily", StartAt: now.Add(time.Hour),
	}, false)
	ok, err := st.Delete(sch.ID)
	if err != nil || !ok {
		t.Fatalf("删除失败: ok=%v err=%v", ok, err)
	}
	if got := len(st.List()); got != 0 {
		t.Fatalf("删除后应为空，实际 %d 条", got)
	}
	if ok, err := st.Delete("sch_missing"); ok || err != nil {
		t.Errorf("删除不存在的 id 应返回 false/nil，实际 %v/%v", ok, err)
	}
}
