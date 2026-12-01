package ui

import (
	"testing"
	"time"
)

// 2026-12-01 横幅自动隐藏的语义，用测试钉死：
// 触摸后 5 秒隐藏、重复触摸不叠加、新预警重置隐藏态。

func TestBannerInitiallyVisible(t *testing.T) {
	var s bannerState
	now := time.Now()
	if s.hidden(now) {
		t.Fatal("初始状态不应隐藏")
	}
}

func TestBannerHidesAfterHold(t *testing.T) {
	var s bannerState
	t0 := time.Now()
	s.hold(t0, 5*time.Second)

	if s.hidden(t0.Add(4 * time.Second)) {
		t.Error("4 秒时不应该隐藏")
	}
	if !s.hidden(t0.Add(5 * time.Second)) {
		t.Error("整 5 秒到期应当隐藏")
	}
	if !s.hidden(t0.Add(5*time.Second + time.Millisecond)) {
		t.Error("5 秒后应该保持隐藏")
	}
}

// 重复触摸只把截止时刻往后推，不是叠加两个 5 秒。
func TestBannerRepeatedHoldDoesNotStack(t *testing.T) {
	var s bannerState
	t0 := time.Now()
	s.hold(t0, 5*time.Second)
	s.hold(t0.Add(3*time.Second), 5*time.Second) // 第二次触摸

	// 若误做成累加，截止会变成 t0+13s；正确应是 t0+8s。
	if s.hidden(t0.Add(7 * time.Second)) {
		t.Error("第二次触摸后仍应显示（截止 t0+8s）")
	}
	if !s.hidden(t0.Add(8*time.Second + time.Millisecond)) {
		t.Error("应从最后一次触摸起 5 秒后隐藏")
	}
}

// 隐藏之后继续触摸（滑动翻页、点按钮）不能把横幅"叫回来"。
func TestBannerHiddenStaysHiddenOnFurtherTouches(t *testing.T) {
	var s bannerState
	t0 := time.Now()
	s.hold(t0, 5*time.Second)
	if !s.hidden(t0.Add(6 * time.Second)) {
		t.Fatal("先决条件：6 秒后应已隐藏")
	}

	s.hold(t0.Add(10*time.Second), 5*time.Second) // 用户继续滑动翻页
	if !s.hidden(t0.Add(10 * time.Second)) {
		t.Error("已隐藏的横幅不应被后续触摸重新唤起")
	}
	if !s.hidden(t0.Add(20 * time.Second)) {
		t.Error("后续触摸后仍应保持隐藏")
	}
}

// 同一批告警反复回报（签名不变）时，不能把已隐藏的横幅又弹出来。
func TestBannerObserveSameSignatureKeepsHidden(t *testing.T) {
	var s bannerState
	t0 := time.Now()
	s.observe("temp/warn/温度 75°C")
	s.hold(t0, 5*time.Second)
	if !s.hidden(t0.Add(6 * time.Second)) {
		t.Fatal("先决条件：6 秒后应已隐藏")
	}
	s.observe("temp/warn/温度 75°C") // 引擎 10 秒一轮，内容没变
	if !s.hidden(t0.Add(6 * time.Second)) {
		t.Error("签名不变时不应重新显示")
	}
}

// 新预警（签名变化）必须重新显示，哪怕上一条刚被触摸隐藏过。
func TestBannerNewAlertResetsHidden(t *testing.T) {
	var s bannerState
	t0 := time.Now()
	s.observe("temp/warn/温度 75°C")
	s.hold(t0, 5*time.Second)
	if !s.hidden(t0.Add(6 * time.Second)) {
		t.Fatal("先决条件：6 秒后应已隐藏")
	}

	s.observe("docker/crit/容器异常 2 个")
	if s.hidden(t0.Add(6 * time.Second)) {
		t.Error("新告警出现后应重新显示")
	}
}

// 告警全部恢复（空签名）也要清状态，否则下一次同一条告警
// 可能因为签名"看起来没变"而被误判成仍然隐藏。
func TestBannerClearedThenSameAlertReturns(t *testing.T) {
	var s bannerState
	t0 := time.Now()
	s.observe("disk/warn/容量 95% · 媒体库")
	s.hold(t0, 5*time.Second)

	s.observe("") // 告警恢复
	if s.hidden(t0.Add(6 * time.Second)) {
		t.Error("告警清空后不应处于隐藏态")
	}

	s.observe("disk/warn/容量 95% · 媒体库") // 同一条告警再次触发
	if s.hidden(t0.Add(6 * time.Second)) {
		t.Error("恢复后再次触发的告警应重新显示")
	}
}
