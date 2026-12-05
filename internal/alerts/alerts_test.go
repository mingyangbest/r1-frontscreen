package alerts

import (
	"strings"
	"testing"
	"time"
)

// 传指针：引擎的 cfg 闭包必须读到测试中途改动后的值（例如关闭总开关）。
func newTestEngine(t *testing.T, cfg *Config) (*Engine, string) {
	t.Helper()
	logPath := t.TempDir() + "/alerts.jsonl"
	return NewEngine(func() Config { return *cfg }, logPath, nil), logPath
}

// 关闭总开关时，恢复记录必须带「已恢复」前缀。
// 旧实现直接复用触发文案，面板上会出现「恢复 · 温度 87°C（阈值 80）」，
// 看着像又报了一次 —— 2026-12-05 洋哥在最近记录里抓到的就是这个。
func TestDisabledRecordsRecoverWithPrefix(t *testing.T) {
	cfg := Config{Enabled: true, TempWarn: 70, TempCrit: 80, Debounce: 1}
	eng, logPath := newTestEngine(t, &cfg)
	now := time.Now()

	eng.Evaluate(Inputs{Now: now, CPUTemp: 85, NetOK: true})
	if got := len(eng.Snapshot()); got != 1 {
		t.Fatalf("先决条件：应有 1 条活跃告警，got %d", got)
	}

	cfg.Enabled = false
	eng.Evaluate(Inputs{Now: now.Add(time.Second), CPUTemp: 85, NetOK: true})

	events := ReadEvents(logPath, 10)
	if len(events) < 2 {
		t.Fatalf("应有触发 + 恢复两条记录，got %d", len(events))
	}
	for _, ev := range events {
		if ev.Kind == "recover" {
			if !strings.HasPrefix(ev.Text, "已恢复") {
				t.Fatalf("恢复文案必须带「已恢复」前缀，got %q", ev.Text)
			}
			return
		}
	}
	t.Fatal("没有找到恢复记录")
}

// 温度恢复正常时，恢复文案报实时读数，不回放触发时的旧数字。
func TestRecoverReportsLiveReading(t *testing.T) {
	cfg := Config{Enabled: true, TempWarn: 70, TempCrit: 80, Debounce: 1}
	eng, logPath := newTestEngine(t, &cfg)
	now := time.Now()

	eng.Evaluate(Inputs{Now: now, CPUTemp: 87, NetOK: true})
	eng.Evaluate(Inputs{Now: now.Add(time.Second), CPUTemp: 65, NetOK: true})

	for _, ev := range ReadEvents(logPath, 10) {
		if ev.Kind == "recover" {
			if !strings.Contains(ev.Text, "65") {
				t.Fatalf("恢复文案应报实时温度 65，got %q", ev.Text)
			}
			if strings.Contains(ev.Text, "87") {
				t.Fatalf("恢复文案不应回放触发时的 87，got %q", ev.Text)
			}
			return
		}
	}
	t.Fatal("没有找到恢复记录")
}

// Docker socket 读不到（-1）时：既不触发，也不能把已触发的算恢复。
// 2026-12-06 的崩溃就是调用方直接解引用 nil 的 Snapshot.Docker。
func TestDockerUnknownKeepsAlertActive(t *testing.T) {
	cfg := Config{Enabled: true, TempWarn: 70, TempCrit: 80, Debounce: 1}
	eng, _ := newTestEngine(t, &cfg)
	now := time.Now()

	eng.Evaluate(Inputs{Now: now, CPUTemp: 50, NetOK: true, DockerAbnormal: 2})
	if got := len(eng.Snapshot()); got != 1 {
		t.Fatalf("先决条件：容器异常应触发，got %d", got)
	}

	eng.Evaluate(Inputs{Now: now.Add(time.Second), CPUTemp: 50, NetOK: true, DockerAbnormal: -1})
	if got := len(eng.Snapshot()); got != 1 {
		t.Fatalf("Docker 未知时不应把容器告警算恢复，got %d", got)
	}
}

// 温度读不到时不恢复：数据源失联不是「降温了」。
func TestUnknownTempKeepsAlertActive(t *testing.T) {
	cfg := Config{Enabled: true, TempWarn: 70, TempCrit: 80, Debounce: 1}
	eng, _ := newTestEngine(t, &cfg)
	now := time.Now()

	eng.Evaluate(Inputs{Now: now, CPUTemp: 87, NetOK: true})
	eng.Evaluate(Inputs{Now: now.Add(time.Second), CPUTemp: 0, NetOK: true})

	if got := len(eng.Snapshot()); got != 1 {
		t.Fatalf("温度读不到时应保持活跃，got %d", got)
	}
}
