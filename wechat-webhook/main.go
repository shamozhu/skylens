package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// 配置
// ---------------------------------------------------------------------------

type Config struct {
	WebhookURL       string
	Channels         map[string]string // channel_name -> webhook_url
	ListenPort       string
	RetryCount       int
	RetryBaseDelay   time.Duration
	RateLimit        int    // 每分钟最大发送条数
	MaxContentLen    int    // 单条企业微信消息最大字节数
	SummaryThreshold int    // 告警数超过此值切换汇总模式（默认 20）
	CompactThreshold int    // 旧字段，仅作向后兼容兜底
	SummaryExamples  int    // 汇总模式每组显示的样例条数（默认 5）
	GrafanaBaseURL   string // Grafana 外部访问基地址，空则不生成跳转链接
}

func loadConfig() Config {
	cfg := Config{
		WebhookURL:       os.Getenv("WECHAT_WEBHOOK_URL"),
		ListenPort:       envStr("LISTEN_PORT", "8090"),
		Channels:         make(map[string]string),
		RetryCount:       envInt("RETRY_COUNT", 3),
		RetryBaseDelay:   envDuration("RETRY_BASE_DELAY", time.Second),
		RateLimit:        envInt("SEND_RATE_LIMIT", 20),
		MaxContentLen:    envInt("MAX_CONTENT_LEN", 3900),
		SummaryThreshold: envInt("SUMMARY_THRESHOLD", 0),
		CompactThreshold: envInt("COMPACT_THRESHOLD", 0),
		SummaryExamples:  envInt("SUMMARY_EXAMPLES", 5),
		GrafanaBaseURL:   strings.TrimSpace(os.Getenv("GRAFANA_BASE_URL")),
	}

	// 阈值兼容逻辑：未显式配置 SUMMARY_THRESHOLD 时，回退到 COMPACT_THRESHOLD（如有），
	// 都没配置则取默认 20。
	if cfg.SummaryThreshold <= 0 {
		if cfg.CompactThreshold > 0 {
			cfg.SummaryThreshold = cfg.CompactThreshold
		} else {
			cfg.SummaryThreshold = 20
		}
	}

	// 解析多通道: "lab:https://...,dc1:https://..."
	raw := os.Getenv("WECHAT_CHANNELS")
	if raw != "" {
		for _, pair := range strings.Split(raw, ",") {
			pair = strings.TrimSpace(pair)
			if idx := strings.Index(pair, ":"); idx > 0 {
				name := strings.TrimSpace(pair[:idx])
				webhookURL := strings.TrimSpace(pair[idx+1:])
				cfg.Channels[name] = webhookURL
			}
		}
	}

	return cfg
}

func envStr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("Invalid integer value for %s=%s, using default %d: %v", key, v, fallback, err)
		return fallback
	}
	return n
}

func envDuration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("Invalid duration value for %s=%s, using default %s: %v", key, v, fallback, err)
		return fallback
	}
	return d
}

// ---------------------------------------------------------------------------
// 限频器
// ---------------------------------------------------------------------------

type RateLimiter struct {
	mu       sync.Mutex
	limit    int
	tokens   int
	lastTime time.Time
}

func NewRateLimiter(limit int) *RateLimiter {
	return &RateLimiter{
		limit:    limit,
		tokens:   limit,
		lastTime: time.Now(),
	}
}

// WaitAndAcquire 等待直到获取令牌（适配分片发送场景）
func (r *RateLimiter) WaitAndAcquire() {
	for {
		if r.Allow() {
			return
		}
		time.Sleep(3 * time.Second)
	}
}

// Allow 返回是否允许发送，并消耗一个令牌
func (r *RateLimiter) Allow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	elapsed := now.Sub(r.lastTime)

	if elapsed >= time.Minute {
		r.tokens = r.limit
		r.lastTime = now
	}

	if r.tokens > 0 {
		r.tokens--
		return true
	}

	return false
}

// ---------------------------------------------------------------------------
// Alertmanager 原生通知格式
// ---------------------------------------------------------------------------

type AlertmanagerPayload struct {
	Alerts []Alert `json:"alerts"`
}

type Alert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    string            `json:"startsAt"`
	EndsAt      string            `json:"endsAt"`
}

// ---------------------------------------------------------------------------
// 通用请求体
// ---------------------------------------------------------------------------

type WebhookRequest struct {
	Message string  `json:"message"`
	Alerts  []Alert `json:"alerts,omitempty"`
}

// ---------------------------------------------------------------------------
// 企业微信消息
// ---------------------------------------------------------------------------

type WechatMessage struct {
	MsgType  string         `json:"msgtype"`
	Markdown WechatMarkdown `json:"markdown"`
}

type WechatMarkdown struct {
	Content string `json:"content"`
}

type WechatResponse struct {
	ErrCode int    `json:"errcode"`
	ErrMsg  string `json:"errmsg"`
}

// ---------------------------------------------------------------------------
// 工具函数
// ---------------------------------------------------------------------------

var (
	statusMap   = map[string]string{"firing": "告警中", "resolved": "已恢复"}
	severityMap = map[string]string{"critical": "严重", "warning": "警告"}
	// datacenterDisplayMap 机房代号到中文展示名的映射
	// 未匹配的代号原样输出（如未来新增的机房）
	datacenterDisplayMap = map[string]string{
		"dc1":   "示例机房1",
		"dc2":   "示例机房2",
		"lab": "实验室",
	}
	// alertTimeFormats Alertmanager 推送的 startsAt/endsAt 兼容格式
	alertTimeFormats = []string{
		"2006-01-02T15:04:05.999999999Z",
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05Z",
		time.RFC3339,
		time.RFC3339Nano,
	}
)

// displayDatacenter 返回机房代号对应的中文展示名，未匹配则原样返回
func displayDatacenter(name string) string {
	if cn, ok := datacenterDisplayMap[name]; ok {
		return cn
	}
	return name
}

// parseAlertTime 解析 Alertmanager 时间字符串
func parseAlertTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("empty time")
	}
	for _, layout := range alertTimeFormats {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unparseable time: %s", s)
}

// formatUTCToCST 将 UTC 时间字符串转换为 Asia/Shanghai 格式
func formatUTCToCST(utcStr string) string {
	if utcStr == "" {
		return "N/A"
	}
	if t, err := parseAlertTime(utcStr); err == nil {
		loc := time.FixedZone("CST", 8*3600)
		return t.In(loc).Format("2006-01-02 15:04:05")
	}
	return utcStr
}

// stripPort 移除 :9100 端口后缀
func stripPort(text string) string {
	if text == "" {
		return text
	}
	return strings.ReplaceAll(text, ":9100", "")
}

// maskURL 隐藏 webhook URL 的关键信息
func maskURL(u string) string {
	if u == "" {
		return "<empty>"
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "<invalid>"
	}
	path := parsed.Path
	if len(path) > 20 {
		path = path[:20]
	}
	return parsed.Hostname() + path + "..."
}

// truncateString 截断字符串到指定字节长度，添加截断标记
func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	truncated := s[:maxLen]
	for i := len(truncated) - 1; i >= 0; i-- {
		if truncated[i] < 0x80 || truncated[i]&0xC0 == 0xC0 {
			truncated = s[:i+1]
			break
		}
	}
	return truncated + "...[截断]"
}

// ---------------------------------------------------------------------------
// 单条告警 markdown 渲染（明细模式）
// ---------------------------------------------------------------------------

// formatAlertText 单条告警 → 多行 markdown 块。
// 状态行不再包含「| 级别:」字段，级别通过头部 emoji 🔴/🟠 表达。
func formatAlertText(alert Alert) string {
	status := alert.Status
	if status == "" {
		status = "firing"
	}
	severity := alert.Labels["severity"]
	if severity == "" {
		severity = "unknown"
	}
	datacenter := alert.Labels["datacenter_name"]
	if datacenter == "" {
		datacenter = "unknown"
	}
	datacenterCN := displayDatacenter(datacenter)

	statusCN := statusMap[status]
	if statusCN == "" {
		statusCN = status
	}
	severityCN := severityMap[severity]
	if severityCN == "" {
		severityCN = severity
	}

	var lines []string

	switch status {
	case "firing":
		icon := "🟠"
		if severity == "critical" {
			icon = "🔴"
		}
		summary := stripPort(alert.Annotations["summary"])
		if summary == "" {
			summary = "告警触发"
		}
		description := strings.TrimSpace(stripPort(alert.Annotations["description"]))
		startsAt := formatUTCToCST(alert.StartsAt)

		lines = append(lines,
			fmt.Sprintf("%s **[%s]** %s", icon, severityCN, summary),
			fmt.Sprintf("> 状态: %s | 机房: %s | 触发时间: %s", statusCN, datacenterCN, startsAt),
		)
		if description != "" {
			for _, descLine := range strings.Split(description, "\n") {
				lines = append(lines, "> "+descLine)
			}
		}

	case "resolved":
		summary := stripPort(alert.Annotations["resolved_summary"])
		if summary == "" {
			summary = stripPort(alert.Annotations["summary"])
		}
		if summary == "" {
			summary = "告警恢复"
		}
		description := strings.TrimSpace(stripPort(alert.Annotations["resolved_description"]))
		if description == "" {
			description = strings.TrimSpace(stripPort(alert.Annotations["description"]))
		}
		endsAt := formatUTCToCST(alert.EndsAt)

		lines = append(lines,
			fmt.Sprintf("🟢 **[已恢复]** %s", summary),
			fmt.Sprintf("> 状态: %s | 机房: %s | 恢复时间: %s", statusCN, datacenterCN, endsAt),
		)
		if description != "" {
			for _, descLine := range strings.Split(description, "\n") {
				lines = append(lines, "> "+descLine)
			}
		}

	default:
		lines = append(lines, fmt.Sprintf("未知状态: %s", status))
	}

	return strings.Join(lines, "\n")
}

// formatAlertmanagerMessage 将 Alertmanager 原生通知格式转换为 Markdown 消息（兼容旧逻辑）
func formatAlertmanagerMessage(payload *AlertmanagerPayload) string {
	if len(payload.Alerts) == 0 {
		return ""
	}

	var alertTexts []string
	for _, alert := range payload.Alerts {
		alertTexts = append(alertTexts, formatAlertText(alert))
	}

	return strings.Join(alertTexts, "\n\n")
}

// ---------------------------------------------------------------------------
// 分组与排序
// ---------------------------------------------------------------------------

// AlertGroup 按 alertname 分组后的结构
type AlertGroup struct {
	Name     string // alertname
	Title    string // 分组标题（从 summary 提取的中文名）
	Severity string // 该组最严重的级别
	Alerts   []Alert
}

// keyLabelPriority 关键标签优先级，用于区分同组内不同对象
var keyLabelPriority = []string{"mountpoint", "device", "interface", "container", "pod", "namespace"}

// extractKeyLabel 按优先级从 labels 中提取关键标签值
func extractKeyLabel(alert Alert) string {
	for _, key := range keyLabelPriority {
		if v := alert.Labels[key]; v != "" {
			return v
		}
	}
	return ""
}

// metricValueRe 匹配描述中的数值（含百分号），取最后一个
var metricValueRe = regexp.MustCompile(`(\d+\.?\d*)\s*%`)

// extractMetricValue 从 description 提取指标数值
func extractMetricValue(alert Alert) string {
	desc := alert.Annotations["description"]
	if alert.Status == "resolved" {
		if d := alert.Annotations["resolved_description"]; d != "" {
			desc = d
		}
	}
	if desc == "" {
		return ""
	}
	matches := metricValueRe.FindAllStringSubmatch(desc, -1)
	if len(matches) == 0 {
		return ""
	}
	return matches[len(matches)-1][1] + "%"
}

// extractGroupTitle 从 summary 中提取分组标题（去掉 - instance [dc] 后缀部分）
func extractGroupTitle(alert Alert) string {
	summary := alert.Annotations["summary"]
	if alert.Status == "resolved" {
		if s := alert.Annotations["resolved_summary"]; s != "" {
			summary = s
		}
	}
	if summary == "" {
		return alert.Labels["alertname"]
	}
	if idx := strings.Index(summary, " - "); idx > 0 {
		return strings.TrimSpace(summary[:idx])
	}
	return strings.TrimSpace(summary)
}

// groupAlertsByName 按 alertname 分组，并按严重级别排序
func groupAlertsByName(alerts []Alert) []AlertGroup {
	groupMap := make(map[string]*AlertGroup)
	severityOrder := map[string]int{"critical": 0, "warning": 1, "resolved": 2}

	for _, alert := range alerts {
		name := alert.Labels["alertname"]
		if name == "" {
			name = "UnknownAlert"
		}

		g, ok := groupMap[name]
		if !ok {
			g = &AlertGroup{
				Name:  name,
				Title: extractGroupTitle(alert),
			}
			groupMap[name] = g
		}
		g.Alerts = append(g.Alerts, alert)
	}

	groups := make([]AlertGroup, 0, len(groupMap))
	for _, g := range groupMap {
		g.Severity = groupEffectiveSeverity(g.Alerts)
		groups = append(groups, *g)
	}

	// 按严重级别排序，同级别按 alertname 排序
	sort.SliceStable(groups, func(i, j int) bool {
		oa, okA := severityOrder[groups[i].Severity]
		ob, okB := severityOrder[groups[j].Severity]
		if !okA {
			oa = 99
		}
		if !okB {
			ob = 99
		}
		if oa != ob {
			return oa < ob
		}
		return groups[i].Name < groups[j].Name
	})

	return groups
}

// severityIcon 根据严重级别返回图标
func severityIcon(severity string) string {
	switch severity {
	case "critical":
		return "🔴"
	case "warning":
		return "🟠"
	case "resolved":
		return "🟢"
	default:
		return "⚪"
	}
}

// groupEffectiveSeverity 计算分组的有效严重级别
// 规则：有 firing 告警时取 firing 中最严重的级别；全部 resolved 时返回 "resolved"
func groupEffectiveSeverity(alerts []Alert) string {
	severityOrder := map[string]int{"critical": 0, "warning": 1, "unknown": 2}
	hasFiring := false
	worstSeverity := "unknown"
	worstOrder := 99

	for _, alert := range alerts {
		if alert.Status != "resolved" {
			hasFiring = true
			sev := alert.Labels["severity"]
			if sev == "" {
				sev = "unknown"
			}
			if o, ok := severityOrder[sev]; ok && o < worstOrder {
				worstSeverity = sev
				worstOrder = o
			}
		}
	}

	if hasFiring {
		return worstSeverity
	}
	return "resolved"
}

// sortAlertsForDisplay 同组内按 severity（critical→warning→unknown→resolved）+ instance 排序
func sortAlertsForDisplay(alerts []Alert) []Alert {
	severityOrder := map[string]int{"critical": 0, "warning": 1, "unknown": 2}
	sorted := make([]Alert, len(alerts))
	copy(sorted, alerts)
	sort.SliceStable(sorted, func(i, j int) bool {
		ai, aj := sorted[i], sorted[j]
		ri, rj := 0, 0
		if ai.Status == "resolved" {
			ri = 1
		}
		if aj.Status == "resolved" {
			rj = 1
		}
		if ri != rj {
			return ri < rj
		}
		if ri == 0 {
			si, ok := severityOrder[ai.Labels["severity"]]
			if !ok {
				si = 99
			}
			sj, ok := severityOrder[aj.Labels["severity"]]
			if !ok {
				sj = 99
			}
			if si != sj {
				return si < sj
			}
		}
		return stripPort(ai.Labels["instance"]) < stripPort(aj.Labels["instance"])
	})
	return sorted
}

// sortAlertsByMetricValueDesc 按指标值降序排序，用于摘要样例取值最大的前 N 条
// 规则：firing 优先于 resolved → 有指标值优先于无指标值 → 值大优先于值小 → instance 字典序兜底
func sortAlertsByMetricValueDesc(alerts []Alert) []Alert {
	sorted := make([]Alert, len(alerts))
	copy(sorted, alerts)
	sort.SliceStable(sorted, func(i, j int) bool {
		ai, aj := sorted[i], sorted[j]

		// firing 优先于 resolved
		ri, rj := 0, 0
		if ai.Status == "resolved" {
			ri = 1
		}
		if aj.Status == "resolved" {
			rj = 1
		}
		if ri != rj {
			return ri < rj
		}

		// 有指标值优先于无指标值
		vi, vj := parseMetricValue(ai), parseMetricValue(aj)
		hasI, hasJ := vi != nil, vj != nil
		if hasI != hasJ {
			return hasI
		}

		// 值大的排前面（降序）
		if hasI && hasJ && *vi != *vj {
			return *vi > *vj
		}

		// 兜底：instance 字典序
		return stripPort(ai.Labels["instance"]) < stripPort(aj.Labels["instance"])
	})
	return sorted
}

// parseMetricValue 从告警中提取指标数值，返回 nil 表示无可用数值
func parseMetricValue(alert Alert) *float64 {
	raw := extractMetricValue(alert)
	if raw == "" {
		return nil
	}
	// extractMetricValue 返回 "95.12%" 格式，去掉百分号后解析
	numStr := strings.TrimSuffix(raw, "%")
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return nil
	}
	return &v
}

// ---------------------------------------------------------------------------
// 汇总模式（> SUMMARY_THRESHOLD）
// ---------------------------------------------------------------------------

// formatSummaryMessage 汇总模式入口，返回完整消息文本
func formatSummaryMessage(alerts []Alert) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("🔴 告警汇总（共 %d 条，超过 %d 条阈值，仅发送汇总）\n",
		len(alerts), cfg.SummaryThreshold))

	groups := groupAlertsByName(alerts)
	for _, g := range groups {
		sb.WriteString("\n")
		sb.WriteString(formatGroupSummaryBlock(g))
	}
	return sb.String()
}

// formatGroupSummaryBlock 单个 alertname 分组的汇总块
// 标题：「🔴 磁盘使用率告警 (120 条)」；全部 resolved 时「🟢 ARM 设备离线 (35 条已恢复)」
func formatGroupSummaryBlock(g AlertGroup) string {
	var sb strings.Builder
	icon := severityIcon(g.Severity)

	countSuffix := fmt.Sprintf("(%d 条)", len(g.Alerts))
	if g.Severity == "resolved" {
		countSuffix = fmt.Sprintf("(%d 条已恢复)", len(g.Alerts))
	}
	sb.WriteString(fmt.Sprintf("%s %s %s\n", icon, g.Title, countSuffix))

	if dist := formatSeverityDistribution(g.Alerts); dist != "" {
		sb.WriteString("> severity: " + dist + "\n")
	}
	if dcLine := formatDatacenterDistribution(g.Alerts); dcLine != "" {
		sb.WriteString("> 机房: " + dcLine + "\n")
	}
	if tr := formatTimeRange(g.Alerts); tr != "" {
		sb.WriteString("> 时间段: " + tr + "\n")
	}

	examples := formatExampleLines(g.Alerts, cfg.SummaryExamples)
	if len(examples) > 0 {
		sb.WriteString("> 告警摘要:\n")
		for _, ex := range examples {
			sb.WriteString(">   • " + ex + "\n")
		}
	}

	if u := buildAlertingURL(g.Name); u != "" {
		sb.WriteString(fmt.Sprintf("> [查看详情 →](%s)\n", u))
	}

	return sb.String()
}

// formatSeverityDistribution 生成 "🔴严重 80 / 🟠警告 40" 行
func formatSeverityDistribution(alerts []Alert) string {
	firingCounts := map[string]int{}
	resolved := 0
	for _, a := range alerts {
		if a.Status == "resolved" {
			resolved++
			continue
		}
		sev := a.Labels["severity"]
		if sev == "" {
			sev = "unknown"
		}
		firingCounts[sev]++
	}
	var parts []string
	for _, sev := range []string{"critical", "warning", "unknown"} {
		c := firingCounts[sev]
		if c == 0 {
			continue
		}
		cn := severityMap[sev]
		if cn == "" {
			cn = sev
		}
		parts = append(parts, fmt.Sprintf("%s%s %d", severityIcon(sev), cn, c))
	}
	if resolved > 0 {
		parts = append(parts, fmt.Sprintf("🟢恢复 %d", resolved))
	}
	return strings.Join(parts, " / ")
}

// formatDatacenterDistribution 生成 "示例机房1(50) 示例机房2(70)" 行；单机房返回空
func formatDatacenterDistribution(alerts []Alert) string {
	counts := map[string]int{}
	for _, a := range alerts {
		dc := a.Labels["datacenter_name"]
		if dc == "" {
			dc = "unknown"
		}
		counts[dc]++
	}
	if len(counts) < 2 {
		return ""
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, dc := range keys {
		parts = append(parts, fmt.Sprintf("%s(%d)", displayDatacenter(dc), counts[dc]))
	}
	return strings.Join(parts, " ")
}

// formatTimeRange 生成 "2026-06-15 10:30 ~ 11:45" 行
// firing 用 StartsAt，resolved 用 EndsAt；跨度 < 1 分钟时合并为单点显示
func formatTimeRange(alerts []Alert) string {
	var minT, maxT time.Time
	first := true
	for _, a := range alerts {
		ts := a.StartsAt
		if a.Status == "resolved" && a.EndsAt != "" {
			ts = a.EndsAt
		}
		t, err := parseAlertTime(ts)
		if err != nil {
			continue
		}
		if first {
			minT, maxT = t, t
			first = false
			continue
		}
		if t.Before(minT) {
			minT = t
		}
		if t.After(maxT) {
			maxT = t
		}
	}
	if first {
		return ""
	}
	loc := time.FixedZone("CST", 8*3600)
	minStr := minT.In(loc).Format("2006-01-02 15:04")
	if maxT.Sub(minT) < time.Minute {
		return minStr
	}
	maxStr := maxT.In(loc).Format("2006-01-02 15:04")
	return minStr + " ~ " + maxStr
}

// formatExampleLines 取指标值最大的前 n 条样例的简化行
// 有指标值时按值降序排列（值最大的排最前），无指标值时退化为 severity + instance 排序
// n <= 0 时使用默认值 5
func formatExampleLines(alerts []Alert, n int) []string {
	if n <= 0 {
		n = 5
	}
	sorted := sortAlertsByMetricValueDesc(alerts)
	limit := n
	if len(sorted) < limit {
		limit = len(sorted)
	}
	lines := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		lines = append(lines, formatSummaryExampleLine(sorted[i]))
	}
	return lines
}

// formatSummaryExampleLine 摘要行：[机房] instance [关键标签 指标值]，resolved 加 🟢 前缀
// 与 formatCompactAlertLine 类似但去掉时间字段
func formatSummaryExampleLine(alert Alert) string {
	instance := stripPort(alert.Labels["instance"])
	dcName := alert.Labels["datacenter_name"]
	if dcName == "" {
		dcName = "unknown"
	}
	dcCN := displayDatacenter(dcName)

	keyLabel := extractKeyLabel(alert)
	metricValue := extractMetricValue(alert)
	var detail string
	switch {
	case keyLabel != "" && metricValue != "":
		detail = keyLabel + " " + metricValue
	case keyLabel != "":
		detail = keyLabel
	case metricValue != "":
		detail = metricValue
	}

	var line string
	if detail != "" {
		line = fmt.Sprintf("[%s] %s %s", dcCN, instance, detail)
	} else {
		line = fmt.Sprintf("[%s] %s", dcCN, instance)
	}
	if alert.Status == "resolved" {
		line = "🟢 " + line
	}
	return line
}

// camelToKebab 将驼峰式（PascalCase）转为中划线小写式（kebab-case）。
// 缩写词（如 ARM、DC、X86）作为一个整体保留，不逐字母拆分。
// 例如：ARMServerDown → arm-server-down，CrossDCMonitorDown → cross-dc-monitor-down
func camelToKebab(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				prev := s[i-1]
				// 小写字母/数字 → 大写字母：插入中划线
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') {
					b.WriteByte('-')
				}
				// 大写字母 → 大写字母+小写字母（缩写边界，如 ARM→Server）：插入中划线
				if prev >= 'A' && prev <= 'Z' && i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z' {
					b.WriteByte('-')
				}
			}
			b.WriteByte(c + 32) // 转小写
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// buildAlertingURL 生成 Grafana 跳转 URL：
//   - 已知映射的告警跳转到对应的 Dashboard 面板
//   - 默认将 alertname 转为 kebab-case 作为 Dashboard UID（/d/<kebab-case>）
// GrafanaBaseURL 未配置时返回空字符串
func buildAlertingURL(alertname string) string {
	if cfg.GrafanaBaseURL == "" {
		return ""
	}
	base := strings.TrimRight(cfg.GrafanaBaseURL, "/")

	// 特殊映射：告警名称与 Dashboard UID 不一致的情况
	switch alertname {
	case "ARMDiskUsageHigh":
		return base + "/d/arm-disk-usage-over-95"
	case "X86DiskUsageHigh":
		return base + "/d/x86-disk-usage-over-95"
	case "ContainerIntranetUnreachable",
		"ContainerInternetUnreachable",
		"ContainerNetworkProbeStale":
		return base + "/d/container-network-status"
	}

	// 默认：alertname 转为 kebab-case 作为 Dashboard UID
	return base + "/d/" + camelToKebab(alertname)
}

// ---------------------------------------------------------------------------
// 明细模式分片：按容量装箱，永不截断
// ---------------------------------------------------------------------------

// 分片头部预留容量。头部仅含「第 X/Y 批（共 N 条）\n\n」，60 字节足够。
const shardHeaderReserve = 60

// alertBlock 单条告警的可装箱单元
type alertBlock struct {
	text string
}

// shardContent 单个分片的未渲染内容
type shardContent struct {
	alertTexts []string
}

// buildAlertBlocks 将告警全局排序后序列化为可装箱单元
// 排序规则：先按 alertname 分组（与 groupAlertsByName 顺序一致），组内按 severity + instance
func buildAlertBlocks(alerts []Alert) []alertBlock {
	groups := groupAlertsByName(alerts)
	blocks := make([]alertBlock, 0, len(alerts))
	for _, g := range groups {
		for _, a := range sortAlertsForDisplay(g.Alerts) {
			blocks = append(blocks, alertBlock{text: formatAlertText(a)})
		}
	}
	return blocks
}

// utf8SafeBound 返回 <= maxBytes 且不切断 UTF-8 多字节字符的边界位置
func utf8SafeBound(s string, maxBytes int) int {
	if maxBytes >= len(s) {
		return len(s)
	}
	if maxBytes <= 0 {
		return 0
	}
	for i := maxBytes; i > 0; i-- {
		b := s[i]
		if b < 0x80 || b&0xC0 == 0xC0 {
			return i
		}
	}
	return maxBytes
}

// splitTextByLines 将文本按行边界切分为多个块，每块 <= maxBytes
// 单行超过 maxBytes 时按 UTF-8 安全边界硬切
func splitTextByLines(text string, maxBytes int) []string {
	if len(text) <= maxBytes || maxBytes <= 0 {
		return []string{text}
	}

	lines := strings.Split(text, "\n")
	var chunks []string
	var cur []string
	curLen := 0

	flush := func() {
		if len(cur) > 0 {
			chunks = append(chunks, strings.Join(cur, "\n"))
			cur = nil
			curLen = 0
		}
	}

	for _, line := range lines {
		if len(line) > maxBytes {
			flush()
			remaining := line
			for len(remaining) > maxBytes {
				cut := utf8SafeBound(remaining, maxBytes)
				if cut <= 0 {
					cut = maxBytes
				}
				chunks = append(chunks, remaining[:cut])
				remaining = remaining[cut:]
			}
			if len(remaining) > 0 {
				cur = append(cur, remaining)
				curLen = len(remaining) + 1
			}
			continue
		}
		addLen := len(line) + 1
		if curLen+addLen > maxBytes && len(cur) > 0 {
			flush()
		}
		cur = append(cur, line)
		curLen += addLen
	}
	flush()
	return chunks
}

// packAlertsIntoShards 将告警块装箱到多个分片，每片渲染后总字节数 <= maxContentLen
// 单条告警自身超过容量时按行边界拆到多片，告警边界能放进同片就同片，否则起新片
func packAlertsIntoShards(blocks []alertBlock, maxContentLen int) []shardContent {
	if len(blocks) == 0 {
		return nil
	}

	capacity := maxContentLen - shardHeaderReserve
	if capacity < 256 {
		capacity = 256
	}

	var shards []shardContent
	current := shardContent{}
	currentSize := 0

	flush := func() {
		if len(current.alertTexts) > 0 {
			shards = append(shards, current)
		}
		current = shardContent{}
		currentSize = 0
	}

	addToCurrent := func(text string) {
		current.alertTexts = append(current.alertTexts, text)
		currentSize += len(text) + 2 // +2 for "\n\n" separator
	}

	for _, b := range blocks {
		size := len(b.text) + 2

		// 单条自身超容量 → 按行拆，每段独立成片
		if size > capacity {
			flush()
			subTexts := splitTextByLines(b.text, capacity-2)
			for _, sub := range subTexts {
				addToCurrent(sub)
				flush()
			}
			continue
		}

		// 当前片放不下 → 起新片
		if currentSize+size > capacity {
			flush()
		}
		addToCurrent(b.text)
	}

	flush()
	return shards
}

// renderShard 渲染单个分片为最终文本
// 多片：首行 "第 X/Y 批（共 N 条）" + 空行 + 各告警以 "\n\n" 分隔
// 单片：直接是各告警以 "\n\n" 分隔
func renderShard(c shardContent, shardIdx, totalShards, totalAlerts int) string {
	var sb strings.Builder
	if totalShards > 1 {
		sb.WriteString(fmt.Sprintf("第 %d/%d 批（共 %d 条）\n\n", shardIdx, totalShards, totalAlerts))
	}
	sb.WriteString(strings.Join(c.alertTexts, "\n\n"))
	return sb.String()
}

// validateShardSizes 兜底校验：单片超出 maxBytes 时按行强制二次拆分
func validateShardSizes(shards []string, maxBytes int) []string {
	result := make([]string, 0, len(shards))
	for i, s := range shards {
		if len(s) <= maxBytes {
			result = append(result, s)
			continue
		}
		log.Printf("WARN: shard exceeds maxBytes (%d > %d), force-splitting at line boundary (idx=%d)",
			len(s), maxBytes, i+1)
		result = append(result, splitTextByLines(s, maxBytes)...)
	}
	return result
}

// prepareShards 纯函数：把告警列表转成最终明细分片文本数组（便于测试）
func prepareShards(alerts []Alert, maxContentLen int) []string {
	if len(alerts) == 0 {
		return nil
	}

	blocks := buildAlertBlocks(alerts)
	shards := packAlertsIntoShards(blocks, maxContentLen)

	totalShards := len(shards)
	rendered := make([]string, 0, totalShards)
	for i, s := range shards {
		rendered = append(rendered, renderShard(s, i+1, totalShards, len(alerts)))
	}

	return validateShardSizes(rendered, maxContentLen)
}

// ---------------------------------------------------------------------------
// 模式切换 + 发送
// ---------------------------------------------------------------------------

// buildMessages 根据告警数量切换明细/汇总模式，返回待发送的多条消息
func buildMessages(alerts []Alert) []string {
	if len(alerts) == 0 {
		return nil
	}
	if len(alerts) > cfg.SummaryThreshold {
		return []string{formatSummaryMessage(alerts)}
	}
	return prepareShards(alerts, cfg.MaxContentLen)
}

// shardAndSend 依据 SUMMARY_THRESHOLD 切换模式后发送，返回是否全部成功
func shardAndSend(alerts []Alert, webhookURL string) bool {
	if len(alerts) == 0 {
		return true
	}

	mode := "detail"
	if len(alerts) > cfg.SummaryThreshold {
		mode = "summary"
		log.Printf("Alerts count %d exceeds summary threshold %d, using summary mode",
			len(alerts), cfg.SummaryThreshold)
	}

	msgs := buildMessages(alerts)
	log.Printf("Built %d message(s) for %d alerts in %s mode", len(msgs), len(alerts), mode)

	allSuccess := true
	for i, m := range msgs {
		rateLimiter.WaitAndAcquire()
		log.Printf("Sending message %d/%d, content_len=%d", i+1, len(msgs), len(m))
		if !sendWechatWithRetry(m, webhookURL) {
			log.Printf("Failed to send message %d/%d", i+1, len(msgs))
			allSuccess = false
		}
	}

	return allSuccess
}

// ---------------------------------------------------------------------------
// 发送企业微信消息（带重试）
// ---------------------------------------------------------------------------

var httpClient = &http.Client{Timeout: 10 * time.Second}

// sendWechatWithRetry 带重试地发送企业微信消息，返回是否成功
func sendWechatWithRetry(content string, webhookURL string) bool {
	if webhookURL == "" {
		log.Println("No webhook URL available")
		return false
	}

	for attempt := 0; attempt <= cfg.RetryCount; attempt++ {
		if attempt > 0 {
			delay := cfg.RetryBaseDelay * time.Duration(1<<uint(attempt-1)) // 1s, 2s, 4s, ...
			log.Printf("Retry attempt %d/%d after %v", attempt, cfg.RetryCount, delay)
			time.Sleep(delay)
		}

		ok := sendWechat(content, webhookURL)
		if ok {
			return true
		}
		log.Printf("Send failed on attempt %d/%d", attempt+1, cfg.RetryCount+1)
	}

	log.Printf("All %d attempts exhausted, giving up", cfg.RetryCount+1)
	return false
}

func sendWechat(content string, webhookURL string) bool {
	log.Printf("Sending to wechat, url=%s, content_len=%d", maskURL(webhookURL), len(content))

	msg := WechatMessage{
		MsgType: "markdown",
		Markdown: WechatMarkdown{
			Content: content,
		},
	}
	body, err := json.Marshal(msg)
	if err != nil {
		log.Printf("Marshal message failed: %s", err)
		return false
	}

	resp, err := httpClient.Post(webhookURL, "application/json", bytes.NewReader(body))
	if err != nil {
		log.Printf("HTTP request failed: %s", err)
		return false
	}
	defer resp.Body.Close()

	var wechatResp WechatResponse
	if err := json.NewDecoder(resp.Body).Decode(&wechatResp); err != nil {
		log.Printf("Decode response failed: %s", err)
		return false
	}

	if wechatResp.ErrCode == 0 {
		log.Printf("Wechat send success, errcode=%d", wechatResp.ErrCode)
		return true
	}

	log.Printf("Wechat send failed, errcode=%d, errmsg=%s", wechatResp.ErrCode, wechatResp.ErrMsg)
	return false
}

// ---------------------------------------------------------------------------
// HTTP 处理
// ---------------------------------------------------------------------------

var (
	cfg         Config
	rateLimiter *RateLimiter
)

func handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	channel := r.URL.Query().Get("channel")

	var req WebhookRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Printf("Invalid JSON body from %s", r.RemoteAddr)
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	webhookURL := cfg.WebhookURL
	if channel != "" {
		if u, ok := cfg.Channels[channel]; ok {
			webhookURL = u
			log.Printf("Matched channel '%s'", channel)
		} else {
			log.Printf("Channel '%s' not found in configured channels: %v, falling back to default",
				channel, channelKeys(cfg.Channels))
		}
	}

	// 处理 Alertmanager 原生格式（支持分片/汇总）
	if len(req.Alerts) > 0 {
		log.Printf("Received Alertmanager payload, channel=%s, alerts_count=%d", channel, len(req.Alerts))
		if !shardAndSend(req.Alerts, webhookURL) {
			log.Printf("Failed to send some shards, channel=%s", channel)
			http.Error(w, "wechat send partially failed", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		return
	}

	// 处理普通 message 字段（兼容旧逻辑）
	message := req.Message
	if message == "" {
		log.Println("Empty message in payload, skipping send")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		return
	}

	preview := message
	if len(preview) > 100 {
		preview = preview[:100]
	}
	log.Printf("Received plain message, channel=%s, message_len=%d, preview=%s", channel, len(message), preview)

	if !rateLimiter.Allow() {
		log.Printf("Rate limit exceeded, dropping message, channel=%s", channel)
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	if len(message) > cfg.MaxContentLen {
		log.Printf("Message too long (%d > %d), truncating", len(message), cfg.MaxContentLen)
		message = truncateString(message, cfg.MaxContentLen)
	}

	if !sendWechatWithRetry(message, webhookURL) {
		log.Printf("Failed to send wechat message after retries, channel=%s", channel)
		http.Error(w, "wechat send failed", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func channelKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// ---------------------------------------------------------------------------
// 主函数
// ---------------------------------------------------------------------------

func main() {
	cfg = loadConfig()
	rateLimiter = NewRateLimiter(cfg.RateLimit)

	if cfg.WebhookURL == "" && len(cfg.Channels) == 0 {
		log.Println("WARNING: WECHAT_WEBHOOK_URL and WECHAT_CHANNELS are not set")
	}
	if len(cfg.Channels) > 0 {
		log.Printf("Channels configured: %v", channelKeys(cfg.Channels))
	} else {
		log.Println("No channels configured, only WECHAT_WEBHOOK_URL will be used if set")
	}

	log.Printf("Retry config: count=%d, base_delay=%v", cfg.RetryCount, cfg.RetryBaseDelay)
	log.Printf("Rate limit: %d/minute", cfg.RateLimit)
	log.Printf("Max content length: %d bytes", cfg.MaxContentLen)
	log.Printf("Summary threshold: %d alerts", cfg.SummaryThreshold)
	if cfg.GrafanaBaseURL != "" {
		log.Printf("Grafana base URL: %s", cfg.GrafanaBaseURL)
	} else {
		log.Println("Grafana base URL: <empty> (summary mode will omit detail link)")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /", handleWebhook)
	mux.HandleFunc("POST /wechat", handleWebhook)
	mux.HandleFunc("GET /health", handleHealth)

	addr := ":" + cfg.ListenPort
	log.Printf("Listening on %s", addr)

	server := &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 120 * time.Second,
	}
	if err := server.ListenAndServe(); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}
