package antigravity

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/h1origin/liquoten/internal/providers"
)

// parseSummary 解析 RetrieveUserQuotaSummary / retrieveUserQuotaSummary。
// 接受顶层或 response 包裹、camelCase 与 snake_case。没有 groups 时返回 nil, nil。
func parseSummary(raw []byte, now time.Time) ([]providers.Section, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("解析额度响应失败: %w", err)
	}
	groups, ok := findGroups(root)
	if !ok {
		return nil, nil
	}
	byName := map[string]providers.Section{}
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		gname, _ := asString(lookup(gm, "displayName", "display_name"))
		buckets, _ := lookup(gm, "buckets")
		arr, _ := buckets.([]any)
		for _, b := range arr {
			bm, ok := b.(map[string]any)
			if !ok {
				continue
			}
			if dis, ok := lookup(bm, "disabled"); ok {
				if flag, isBool := dis.(bool); isBool && flag {
					continue
				}
			}
			id, _ := asString(lookup(bm, "bucketId", "bucket_id"))
			window, _ := asString(lookup(bm, "window"))
			kind := windowKind(window, id)
			if kind == "" {
				continue
			}
			sec, ok := quotaSection(poolOf(gname, id), kind, bm, now)
			if !ok {
				continue
			}
			if prev, exists := byName[sec.Name]; !exists || sec.UsedPct > prev.UsedPct {
				byName[sec.Name] = sec
			}
		}
	}
	return ordered(byName), nil
}

// parseUserStatus 解析 GetUserStatus 里的按模型 quotaInfo。
// 这是比摘要更弱的回退：Gemini 与 Claude/GPT 只记 5 小时窗口，Argon 记周窗口。
func parseUserStatus(raw []byte, now time.Time) ([]providers.Section, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("解析额度响应失败: %w", err)
	}
	byName := map[string]providers.Section{}
	var walk func(any)
	walk = func(v any) {
		switch n := v.(type) {
		case map[string]any:
			if q, ok := lookup(n, "quotaInfo", "quota_info"); ok {
				if qm, ok := q.(map[string]any); ok {
					if sec, ok := modelSection(n, qm, now); ok {
						if prev, exists := byName[sec.Name]; !exists || sec.UsedPct > prev.UsedPct {
							byName[sec.Name] = sec
						}
					}
				}
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(root)
	return ordered(byName), nil
}

func modelSection(model, quota map[string]any, now time.Time) (providers.Section, bool) {
	label, _ := asString(lookup(model, "label", "displayName", "display_name"))
	low := strings.ToLower(label)
	if low == "" || strings.Contains(low, "image") || strings.Contains(low, "imagen") || strings.Contains(low, "veo") {
		return providers.Section{}, false
	}
	pool := poolOf(label, label)
	if pool == "" {
		pool = "gemini"
	}
	kind := "5-hour quota"
	if pool == "argon" || strings.Contains(low, "weekly") || strings.Contains(low, "week") {
		kind = "1-week quota"
	}
	return quotaSection(pool, kind, quota, now)
}

func quotaSection(pool, kind string, fields map[string]any, now time.Time) (providers.Section, bool) {
	name := kind
	if pool != "" {
		name = pool + " " + kind
	}
	var remaining *float64
	if v, ok := lookup(fields, "remainingFraction", "remaining_fraction"); ok {
		if f, ok := asFloat(v); ok {
			remaining = &f
		}
	}
	var reset time.Time
	if v, ok := lookup(fields, "resetTime", "reset_time"); ok {
		if t, ok := asTime(v); ok {
			reset = t
		}
	}
	s := providers.Section{Name: name, Remaining: -1}
	switch {
	case remaining != nil:
		r := *remaining
		if r > 1 && r <= 100 {
			r = r / 100
		}
		if r < 0 {
			r = 0
		}
		if r > 1 {
			r = 1
		}
		s.UsedPct = (1 - r) * 100
	case !reset.IsZero() && reset.After(now):
		// proto3 会省略 0，只留下一次重置时间，表示这个窗口已经用完。
		s.UsedPct = 100
	case !reset.IsZero():
		s.UsedPct = 0
	default:
		return providers.Section{}, false
	}
	if !reset.IsZero() {
		if now.After(reset) {
			s.UsedPct = 0
			s.ResetAt = time.Time{}
		} else {
			s.ResetAt = reset
		}
	}
	return s, true
}

func poolOf(groupName, bucketID string) string {
	if pool := poolFrom(bucketID); pool != "" {
		return pool
	}
	return poolFrom(groupName)
}

func poolFrom(s string) string {
	low := strings.ToLower(s)
	switch {
	case strings.Contains(low, "argon"):
		return "argon"
	case strings.HasPrefix(low, "3p") || strings.Contains(low, "3p-") || strings.Contains(low, "claude") || strings.Contains(low, "gpt"):
		return "claude"
	case strings.Contains(low, "gemini"):
		return "gemini"
	default:
		return ""
	}
}

func windowKind(window, bucketID string) string {
	w := strings.ToLower(window + " " + bucketID)
	switch {
	case strings.Contains(w, "week"):
		return "1-week quota"
	case strings.Contains(w, "5h") || strings.Contains(w, "5-hour") || strings.Contains(w, "5 hour") || strings.Contains(w, "five") || strings.Contains(w, "session"):
		return "5-hour quota"
	default:
		return ""
	}
}

func ordered(byName map[string]providers.Section) []providers.Section {
	if len(byName) == 0 {
		return nil
	}
	out := make([]providers.Section, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return sectionOrder(out[i].Name) < sectionOrder(out[j].Name)
	})
	return out
}

// geminiSections 只保留 Gemini 池。Claude/GPT 与 Argon 仍会从接口里解析出来，
// 但不写入卡片：菜单栏只展示 Gemini 的 5 小时和每周窗口。
func geminiSections(in []providers.Section) []providers.Section {
	if len(in) == 0 {
		return nil
	}
	out := make([]providers.Section, 0, len(in))
	for _, s := range in {
		if strings.HasPrefix(s.Name, "gemini ") {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sectionOrder(name string) int {
	pool := 3
	switch {
	case strings.HasPrefix(name, "gemini "):
		pool = 0
	case strings.HasPrefix(name, "claude "):
		pool = 1
	case strings.HasPrefix(name, "argon "):
		pool = 2
	}
	kind := 2
	switch {
	case strings.HasSuffix(name, "5-hour quota"):
		kind = 0
	case strings.HasSuffix(name, "1-week quota"):
		kind = 1
	}
	return pool*10 + kind
}

func findGroups(v any) ([]any, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	if g, ok := lookup(m, "groups"); ok {
		arr, ok := g.([]any)
		return arr, ok
	}
	if resp, ok := lookup(m, "response"); ok {
		return findGroups(resp)
	}
	return nil, false
}

func lookup(m map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v, true
		}
	}
	for mk, mv := range m {
		if mv == nil {
			continue
		}
		for _, k := range keys {
			if strings.EqualFold(mk, k) {
				return mv, true
			}
		}
	}
	return nil, false
}

func asString(v any, ok bool) (string, bool) {
	if !ok || v == nil {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func asTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case string:
		return parseTimeString(t)
	case float64:
		return unixTime(int64(t))
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			f, ferr := t.Float64()
			if ferr != nil {
				return time.Time{}, false
			}
			n = int64(f)
		}
		return unixTime(n)
	case map[string]any:
		if sec, ok := lookup(t, "seconds"); ok {
			return asTime(sec)
		}
		return time.Time{}, false
	default:
		return time.Time{}, false
	}
}

func parseTimeString(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return unixTime(n)
	}
	return time.Time{}, false
}

func unixTime(n int64) (time.Time, bool) {
	if n <= 0 {
		return time.Time{}, false
	}
	if n > 1e12 {
		return time.UnixMilli(n).UTC(), true
	}
	return time.Unix(n, 0).UTC(), true
}
