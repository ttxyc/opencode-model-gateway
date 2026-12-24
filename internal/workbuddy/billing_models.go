package workbuddy

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// 免费套餐可用性档位（FreeTier 取值）：
//   pro-only   : 命中 modelTiers 中启用的 paywall 规则，免费套餐不可用
//   free-line  : 属于免费/付费配对线的免费线（freeId），免费额度内或限时免费 0 积分，超量/到期切付费线
//   free-now   : 当前处于生效中的限时免费活动，活动期内 0 积分
//   free       : 免费套餐可选，标称倍率 x0.00 且无额外配对说明
//   paid       : 免费套餐可选，按 credits 倍率消耗积分

const (
	FreeTierProOnly  = "pro-only"
	FreeTierFreeLine = "free-line"
	FreeTierFreeNow  = "free-now"
	FreeTierFree     = "free"
	FreeTierPaid     = "paid"
)

type modelTierRule struct {
	ID               string   `json:"id"`
	AccessMode       string   `json:"accessMode"`
	Tier             string   `json:"tier"`
	RequiredUserType string   `json:"requiredUserType"`
	Enabled          *bool    `json:"enabled"`
	ModelIDs         []string `json:"modelIds"`
}

type modelPromotionRule struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Enabled  *bool    `json:"enabled"`
	ModelIDs []string `json:"modelIds"`
	Schedule struct {
		Timezone   string `json:"timezone"`
		ValidFrom  string `json:"validFrom"`
		ValidUntil string `json:"validUntil"`
	} `json:"schedule"`
}

type paidLineRule struct {
	DisplayName     string `json:"displayName"`
	FreeID          string `json:"freeId"`
	PaidID          string `json:"paidId"`
	AllowPaidSwitch bool   `json:"allowPaidSwitch"`
}

var creditNumRe = regexp.MustCompile(`(\d+(?:\.\d+)?)`)

// parseCreditRate 解析 "x0.10 credits" / "0.10x" 这类倍率字符串为浮点数；空或无法解析返回 -1。
func parseCreditRate(s string) float64 {
	m := creditNumRe.FindStringSubmatch(s)
	if len(m) < 2 {
		return -1
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return -1
	}
	return v
}

// parsePromoTime 解析 /v3/config 促销起止时间（支持 RFC3339 和 "2006-01-02 15:04:05"），按配置时区或 UTC+8 兜底。
func parsePromoTime(s, tz string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	loc := time.FixedZone("UTC+8", 8*3600)
	if tz != "" && strings.EqualFold(tz, "Asia/Shanghai") {
		if l, err := time.LoadLocation("Asia/Shanghai"); err == nil {
			loc = l
		}
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, loc); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// isPromoActive 判断限时免费活动在当前时刻是否生效（与官方客户端 isPromotionActive 的 schedule 窗口一致）。
func isPromoActive(p modelPromotionRule, now time.Time) bool {
	if p.Enabled != nil && !*p.Enabled {
		return false
	}
	start, okStart := parsePromoTime(p.Schedule.ValidFrom, p.Schedule.Timezone)
	end, okEnd := parsePromoTime(p.Schedule.ValidUntil, p.Schedule.Timezone)
	if okStart && now.Before(start) {
		return false
	}
	if okEnd && !now.Before(end) {
		return false
	}
	return okStart || okEnd
}

// formatPromoUntil 格式化促销截止时间（优先按配置时区显示，如 "12-26 20:00"）。
func formatPromoUntil(until, tz string) string {
	t, ok := parsePromoTime(until, tz)
	if !ok {
		return ""
	}
	if tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			t = t.In(l)
		}
	}
	return t.Format("01-02 15:04")
}

// applyModelBillingInfo 根据 /v3/config 顶层的 modelTiers / modelPromotions / productFeaturesConfig
// 为单个模型计算消耗倍率补充说明、免费套餐可用性以及免费/付费配对线信息。
func applyModelBillingInfo(info *ModelInfo, now time.Time, tiers []modelTierRule, promos []modelPromotionRule, paidLines []paidLineRule, allCredits map[string]string) {
	creditsStr := strings.TrimSpace(info.Credits)
	rate := parseCreditRate(creditsStr)
	isFreeNow := false
	earliestEnd := ""

	for _, p := range promos {
		if !containsStr(p.ModelIDs, info.ID) || !isPromoActive(p, now) {
			continue
		}
		isDiscount := strings.EqualFold(p.Kind, "discount") || p.Kind == ""
		if isDiscount {
			isFreeNow = true
			if _, ok := parsePromoTime(p.Schedule.ValidUntil, p.Schedule.Timezone); ok {
				formatted := formatPromoUntil(p.Schedule.ValidUntil, p.Schedule.Timezone)
				if earliestEnd == "" || isBeforePromo(p.Schedule.ValidUntil, earliestEnd, p.Schedule.Timezone) {
					earliestEnd = formatted
				}
			}
		}
	}

	// 配对线（ModelRateLimitCap.lines）：免费线 freeId 与付费切换线 paidId 配对
	var myLine *paidLineRule
	for i := range paidLines {
		l := &paidLines[i]
		if l.FreeID == info.ID || l.PaidID == info.ID {
			myLine = l
			break
		}
	}

	proOnly := false
	for _, t := range tiers {
		enabled := t.Enabled == nil || *t.Enabled
		if enabled && strings.EqualFold(t.AccessMode, "paywall") && containsStr(t.ModelIDs, info.ID) {
			proOnly = true
			break
		}
	}

	switch {
	case proOnly:
		info.FreeTier = FreeTierProOnly
		info.CreditsNote = "免费套餐不可用（需升级）"
	case myLine != nil && myLine.FreeID == info.ID:
		info.FreeTier = FreeTierFreeLine
		info.PaidLineID = myLine.PaidID
		info.PaidLineCredits = strings.TrimSpace(allCredits[myLine.PaidID])
		if info.PaidLineCredits == "" {
			info.PaidLineCredits = "—"
		}
		if isFreeNow {
			if earliestEnd != "" {
				info.CreditsNote = fmt.Sprintf("限免至 %s；免费额度用完后切付费线 %s", earliestEnd, info.PaidLineCredits)
			} else {
				info.CreditsNote = fmt.Sprintf("活动免费中；免费额度用完后切付费线 %s", info.PaidLineCredits)
			}
		} else {
			info.CreditsNote = fmt.Sprintf("每日免费额度内免费；超出后切付费线 %s", info.PaidLineCredits)
		}
	case isFreeNow || rate == 0:
		if isFreeNow {
			info.FreeTier = FreeTierFreeNow
			if earliestEnd != "" {
				info.CreditsNote = "限时免费至 " + earliestEnd
			} else {
				info.CreditsNote = "限时免费中"
			}
		} else {
			info.FreeTier = FreeTierFree
			info.CreditsNote = "标称免费"
		}
	default:
		info.FreeTier = FreeTierPaid
		info.CreditsNote = "可用，按倍率扣积分"
	}

	// 如果本身就是付费切换线（paidId），打上 PaidLine 标记并指出对应的免费线
	for _, l := range paidLines {
		if l.PaidID == info.ID && l.PaidID != "" {
			info.PaidLine = true
			if myLine == nil || myLine.PaidID == info.ID {
				info.PaidLineID = l.FreeID
			}
			break
		}
	}
}

// isBeforePromo 比较两个促销截止时间字符串（按各自时区解析为绝对时间比较）。
func isBeforePromo(a, b, tz string) bool {
	ta, oka := parsePromoTime(a, tz)
	tb, okb := parsePromoTime(b, tz)
	if !oka || !okb {
		return a < b
	}
	return ta.Before(tb)
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
