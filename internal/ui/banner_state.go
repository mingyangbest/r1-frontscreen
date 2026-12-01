package ui

import "time"

// bannerState 异常横幅的显示 / 隐藏状态。
//
// 规则（2026-12-01 洋哥定）：
//   - 横幅可以提示预警，但不能长期固定占着屏幕顶部；
//   - 用户触摸屏幕后开始 5 秒倒计时，到期隐藏（告警本身仍然活跃）；
//   - 反复触摸只把截止时刻往后推，不叠加计时器 —— 连续滑动翻页不会让
//     横幅忽隐忽现，也不会因为"起了多个倒计时"提前消失；
//   - 告警内容一变（新告警 / 级别变了 / 文案变了），隐藏态清零重新显示，
//     避免"触碰隐藏过一次，后面新来的告警被一并吞掉"。
//
// 只存一个绝对截止时刻而不是 time.Timer：渲染循环每帧本来就在跑，
// 判一次时间比维护回调便宜，也从根上排除了"重复起计时器"这类问题。
type bannerState struct {
	hideAt time.Time // 零值 = 尚未启动倒计时
	sig    string    // 当前告警集合的指纹
}

// observe 观察最新的告警指纹；与上次不同就清掉倒计时，让新预警重新露出来。
func (s *bannerState) observe(sig string) {
	if sig != s.sig {
		s.sig = sig
		s.hideAt = time.Time{}
	}
}

// hold 触摸后延长显示：截止时刻设为 now+d。
// 重复调用是覆盖而不是累加，所以连点十下也只是"最后一次触摸后再看 5 秒"。
//
// 已经隐藏的直接忽略：用户接下来滑动翻页、点按钮还会产生触摸，
// 若每次都把截止时刻推到未来，hidden 会瞬间变回 false，横幅就被
// "叫回来"了 —— 隐藏应该是一次性的，只有告警内容变化才能让它重新出现。
func (s *bannerState) hold(now time.Time, d time.Duration) {
	if s.hidden(now) {
		return
	}
	s.hideAt = now.Add(d)
}

// hidden 倒计时是否已到期（到期即隐藏）。
func (s *bannerState) hidden(now time.Time) bool {
	return !s.hideAt.IsZero() && !now.Before(s.hideAt)
}
