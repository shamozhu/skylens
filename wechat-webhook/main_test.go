package main

import (
	"fmt"
	"strings"
	"testing"
)

// makeAlert 构造测试告警
func makeAlert(alertname, severity, instance, dc, summary, description string, status ...string) Alert {
	st := "firing"
	if len(status) > 0 {
		st = status[0]
	}
	return Alert{
		Status: st,
		Labels: map[string]string{
			"alertname":       alertname,
			"severity":        severity,
			"instance":        instance,
			"datacenter_name": dc,
		},
		Annotations: map[string]string{
			"summary":     summary,
			"description": description,
		},
		StartsAt: "2026-06-13T10:30:00Z",
		EndsAt:   "2026-06-13T11:30:00Z",
	}
}

// ---------------------------------------------------------------------------
// 明细模式（≤ SUMMARY_THRESHOLD）
// ---------------------------------------------------------------------------

// TestPrepareShards_Empty 0 条告警
func TestPrepareShards_Empty(t *testing.T) {
	shards := prepareShards(nil, 4096)
	if len(shards) != 0 {
		t.Fatalf("expected 0 shards, got %d", len(shards))
	}
}

// TestPrepareShards_SingleAlert 1 条普通告警，单片，不带分页头部，不带组标题
func TestPrepareShards_SingleAlert(t *testing.T) {
	alerts := []Alert{
		makeAlert("DiskAlert", "warning", "10.0.0.1:9100", "dc1",
			"磁盘使用率超过 80% - 10.0.0.1 [dc1]", "/data 使用率 85%"),
	}
	shards := prepareShards(alerts, 4096)
	if len(shards) != 1 {
		t.Fatalf("expected 1 shard, got %d", len(shards))
	}
	s := shards[0]
	if strings.Contains(s, "第 ") || strings.Contains(s, "批") {
		t.Errorf("single shard should not contain pagination header: %q", s)
	}
	if strings.Contains(s, "━━") {
		t.Errorf("detail mode should not render group title: %q", s)
	}
	if !strings.Contains(s, "磁盘使用率超过 80%") {
		t.Errorf("expected alert content in shard, got: %q", s)
	}
}

// TestFormatAlertText_NoSeverityField 单条告警状态行不包含 "| 级别:"
func TestFormatAlertText_NoSeverityField(t *testing.T) {
	a := makeAlert("DiskAlert", "critical", "10.0.0.1:9100", "dc1", "磁盘 - X", "95%")
	text := formatAlertText(a)
	if strings.Contains(text, "| 级别:") || strings.Contains(text, "级别:") {
		t.Errorf("firing alert should not contain '| 级别:' field, got: %q", text)
	}
	// 仍应包含状态、机房、触发时间
	if !strings.Contains(text, "状态: 告警中") {
		t.Errorf("expected '状态: 告警中', got: %q", text)
	}
	if !strings.Contains(text, "机房: 示例机房1") {
		t.Errorf("expected '机房: 示例机房1', got: %q", text)
	}
	if !strings.Contains(text, "触发时间: ") {
		t.Errorf("expected '触发时间:' field, got: %q", text)
	}
	// emoji + [严重] 仍保留
	if !strings.HasPrefix(text, "🔴 **[严重]**") {
		t.Errorf("expected '🔴 **[严重]**' prefix, got: %q", text)
	}
}

// TestFormatAlertText_Resolved resolved 告警仍是 🟢 + [已恢复]
func TestFormatAlertText_Resolved(t *testing.T) {
	a := makeAlert("DiskAlert", "critical", "10.0.0.1:9100", "dc1", "磁盘 - X", "65%", "resolved")
	text := formatAlertText(a)
	if !strings.HasPrefix(text, "🟢 **[已恢复]**") {
		t.Errorf("expected '🟢 **[已恢复]**' prefix, got: %q", text)
	}
	if !strings.Contains(text, "恢复时间: ") {
		t.Errorf("expected '恢复时间:' field, got: %q", text)
	}
	if strings.Contains(text, "| 级别:") {
		t.Errorf("resolved alert should not contain '| 级别:', got: %q", text)
	}
}

// TestPrepareShards_NeverTruncate 单条超长告警必须拆分而不是截断
func TestPrepareShards_NeverTruncate(t *testing.T) {
	hugeDesc := strings.Repeat("非常长的描述行内容\n", 500)
	alerts := []Alert{
		makeAlert("HugeAlert", "critical", "10.0.0.1:9100", "dc1",
			"巨型告警", hugeDesc),
	}
	shards := prepareShards(alerts, 4096)
	if len(shards) < 2 {
		t.Fatalf("expected multi-shard for oversize alert, got %d", len(shards))
	}
	for i, s := range shards {
		if len(s) > 4096 {
			t.Errorf("shard %d exceeds max bytes: %d > 4096", i+1, len(s))
		}
		if strings.Contains(s, "[截断]") {
			t.Errorf("shard %d contains truncation marker: %q", i+1, s)
		}
	}
}

// TestPrepareShards_HeaderFormat 多分片头部仅 "第 X/Y 批（共 N 条）"，无"分组:"行
func TestPrepareShards_HeaderFormat(t *testing.T) {
	var alerts []Alert
	for i := 0; i < 15; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "warning",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1",
			"磁盘 - 10.0.0.X [dc1]",
			strings.Repeat("disk usage detail line\n", 5)))
	}
	for i := 0; i < 5; i++ {
		alerts = append(alerts, makeAlert("MemAlert", "critical",
			fmt.Sprintf("10.0.1.%d:9100", i), "dc1",
			"内存 - 10.0.1.X [dc1]",
			strings.Repeat("mem usage detail line\n", 5)))
	}
	shards := prepareShards(alerts, 2048) // 小容量强制分片

	if len(shards) < 2 {
		t.Fatalf("expected multi-shard, got %d", len(shards))
	}

	for i, s := range shards {
		if len(s) > 2048 {
			t.Errorf("shard %d exceeds max bytes: %d > 2048", i+1, len(s))
		}
		expectedHeader := fmt.Sprintf("第 %d/%d 批（共 20 条）", i+1, len(shards))
		if !strings.HasPrefix(s, expectedHeader) {
			t.Errorf("shard %d header mismatch:\nwant prefix: %q\ngot start:    %q",
				i+1, expectedHeader, firstLine(s))
		}
		// 不应包含"分组:"行
		if strings.Contains(s, "分组:") {
			t.Errorf("shard %d should not contain '分组:' line: %q", i+1, firstFewLines(s, 3))
		}
		// 不应包含组标题装饰
		if strings.Contains(s, "━━") {
			t.Errorf("shard %d should not render group title (━━): %q", i+1, firstFewLines(s, 5))
		}
		// 不应包含跨片范围标记
		if strings.Contains(s, "[本片 ") {
			t.Errorf("shard %d should not contain '[本片 ' marker: %q", i+1, firstFewLines(s, 5))
		}
		if strings.Contains(s, "单条续接") {
			t.Errorf("shard %d should not contain '单条续接' marker: %q", i+1, firstFewLines(s, 5))
		}
	}
}

// TestPrepareShards_MixedFiringResolved 混合 firing 和 resolved
func TestPrepareShards_MixedFiringResolved(t *testing.T) {
	alerts := []Alert{
		makeAlert("DiskAlert", "critical", "10.0.0.1:9100", "dc1", "严重磁盘", "95%", "firing"),
		makeAlert("DiskAlert", "warning", "10.0.0.2:9100", "dc1", "警告磁盘", "85%", "firing"),
		makeAlert("DiskAlert", "warning", "10.0.0.3:9100", "dc1", "已恢复", "70%", "resolved"),
	}
	shards := prepareShards(alerts, 4096)
	if len(shards) != 1 {
		t.Fatalf("expected 1 shard, got %d", len(shards))
	}
	s := shards[0]
	// 单片：无组标题
	if strings.Contains(s, "━━") {
		t.Errorf("single shard should not render group title: %q", s)
	}
	// 排序：critical → warning → resolved
	idxCrit := strings.Index(s, "严重磁盘")
	idxWarn := strings.Index(s, "警告磁盘")
	idxRes := strings.Index(s, "已恢复")
	if idxCrit < 0 || idxWarn < 0 || idxRes < 0 {
		t.Fatalf("missing alerts in shard: %q", s)
	}
	if !(idxCrit < idxWarn && idxWarn < idxRes) {
		t.Errorf("expected order critical < warning < resolved, got crit=%d warn=%d res=%d",
			idxCrit, idxWarn, idxRes)
	}
}

// TestPrepareShards_NoOverflow 大量混合告警不超出限制（明细模式上限假设 ≤20）
func TestPrepareShards_NoOverflow(t *testing.T) {
	var alerts []Alert
	severities := []string{"critical", "warning"}
	statuses := []string{"firing", "resolved"}
	for i := 0; i < 20; i++ {
		alerts = append(alerts, makeAlert(
			fmt.Sprintf("Alert%d", i%5),
			severities[i%2],
			fmt.Sprintf("10.0.0.%d:9100", i),
			"dc1",
			fmt.Sprintf("告警 #%d - X [dc1]", i),
			fmt.Sprintf("描述 #%d: usage %d%%", i, i%100),
			statuses[i%2],
		))
	}
	shards := prepareShards(alerts, 4096)

	if len(shards) == 0 {
		t.Fatalf("expected non-empty shards")
	}
	for i, s := range shards {
		if len(s) > 4096 {
			t.Errorf("shard %d exceeds max bytes: %d > 4096", i+1, len(s))
		}
		if strings.Contains(s, "[截断]") {
			t.Errorf("shard %d contains truncation marker", i+1)
		}
	}
}

// TestPrepareShards_HeaderTotalCount 验证头部总数与实际匹配
func TestPrepareShards_HeaderTotalCount(t *testing.T) {
	var alerts []Alert
	for i := 0; i < 18; i++ {
		alerts = append(alerts, makeAlert("CPUAlert", "warning",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1",
			"CPU 告警", strings.Repeat("X", 200)))
	}
	shards := prepareShards(alerts, 2048)
	if len(shards) < 2 {
		t.Fatalf("expected multi-shard, got %d", len(shards))
	}
	for i, s := range shards {
		if !strings.Contains(s, "共 18 条") {
			t.Errorf("shard %d should contain '共 18 条', got first line: %q", i+1, firstLine(s))
		}
	}
}

// ---------------------------------------------------------------------------
// 汇总模式（> SUMMARY_THRESHOLD）
// ---------------------------------------------------------------------------

// TestFormatSummaryMessage_HeaderAndBlocks 顶部统计 + 多组汇总块
func TestFormatSummaryMessage_HeaderAndBlocks(t *testing.T) {
	cfg.SummaryThreshold = 20
	cfg.GrafanaBaseURL = "https://grafana.example.com"
	defer func() { cfg.GrafanaBaseURL = "" }()

	var alerts []Alert
	for i := 0; i < 25; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "critical",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1",
			"磁盘使用率告警 - X [dc1]", fmt.Sprintf("%d%%", 90+i%5)))
	}
	for i := 0; i < 10; i++ {
		alerts = append(alerts, makeAlert("MemAlert", "warning",
			fmt.Sprintf("10.0.1.%d:9100", i), "dc2",
			"内存使用率告警 - X [dc2]", fmt.Sprintf("%d%%", 80+i%5)))
	}

	msg := formatSummaryMessage(alerts)

	// 顶部统计行
	if !strings.Contains(msg, "告警汇总（共 35 条") {
		t.Errorf("missing summary header: %q", firstFewLines(msg, 2))
	}
	if !strings.Contains(msg, "超过 20 条阈值") {
		t.Errorf("expected threshold info in header, got: %q", firstFewLines(msg, 2))
	}

	// 分组标题（无 ━━ 装饰，单行）
	if !strings.Contains(msg, "🔴 磁盘使用率告警 (25 条)") {
		t.Errorf("missing/wrong disk group title: %q", msg)
	}
	if !strings.Contains(msg, "🟠 内存使用率告警 (10 条)") {
		t.Errorf("missing/wrong mem group title: %q", msg)
	}

	// severity 分布
	if !strings.Contains(msg, "🔴严重 25") {
		t.Errorf("missing disk severity dist: %q", msg)
	}
	if !strings.Contains(msg, "🟠警告 10") {
		t.Errorf("missing mem severity dist: %q", msg)
	}

	// 告警摘要标题
	if !strings.Contains(msg, "告警摘要:") {
		t.Errorf("missing '告警摘要:' label: %q", msg)
	}

	// Grafana 链接
	if !strings.Contains(msg, "查看详情 →") {
		t.Errorf("missing detail link label: %q", msg)
	}
	if !strings.Contains(msg, "/d/disk-alert") {
		t.Errorf("missing/wrong DiskAlert URL encoding: %q", msg)
	}
	if !strings.Contains(msg, "/d/mem-alert") {
		t.Errorf("missing/wrong MemAlert URL encoding: %q", msg)
	}
}

// TestFormatSummaryMessage_MultiDc 多机房显示机房分布行
func TestFormatSummaryMessage_MultiDc(t *testing.T) {
	cfg.SummaryThreshold = 20
	var alerts []Alert
	for i := 0; i < 15; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "warning",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1", "磁盘 - X", "85%"))
	}
	for i := 0; i < 10; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "warning",
			fmt.Sprintf("10.0.1.%d:9100", i), "dc2", "磁盘 - X", "85%"))
	}
	msg := formatSummaryMessage(alerts)

	if !strings.Contains(msg, "机房:") {
		t.Errorf("multi-dc summary should contain '机房:' line: %q", msg)
	}
	if !strings.Contains(msg, "示例机房1(15)") {
		t.Errorf("expected '示例机房1(15)' in dc dist, got: %q", msg)
	}
	if !strings.Contains(msg, "示例机房2(10)") {
		t.Errorf("expected '示例机房2(10)' in dc dist, got: %q", msg)
	}
}

// TestFormatSummaryMessage_SingleDc 单机房不显示机房分布行
func TestFormatSummaryMessage_SingleDc(t *testing.T) {
	cfg.SummaryThreshold = 20
	var alerts []Alert
	for i := 0; i < 25; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "warning",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1", "磁盘 - X", "85%"))
	}
	msg := formatSummaryMessage(alerts)

	if strings.Contains(msg, "> 机房:") {
		t.Errorf("single-dc summary should NOT contain '> 机房:' line: %q", msg)
	}
}

// TestFormatSummaryMessage_AllResolved 全部 resolved → 🟢 标题 + 🟢恢复 N
func TestFormatSummaryMessage_AllResolved(t *testing.T) {
	cfg.SummaryThreshold = 20
	var alerts []Alert
	for i := 0; i < 25; i++ {
		alerts = append(alerts, makeAlert("ARMServerDown", "warning",
			fmt.Sprintf("10.0.2.%d:9100", i), "dc1",
			"ARM 设备离线", "已恢复", "resolved"))
	}
	msg := formatSummaryMessage(alerts)

	if !strings.Contains(msg, "🟢") {
		t.Errorf("all-resolved summary should contain 🟢: %q", msg)
	}
	if !strings.Contains(msg, "🟢恢复 25") {
		t.Errorf("expected '🟢恢复 25' in severity dist, got: %q", msg)
	}
	if !strings.Contains(msg, "(25 条已恢复)") {
		t.Errorf("expected '(25 条已恢复)' suffix in group title, got: %q", msg)
	}
}

// TestFormatSummaryMessage_NoGrafanaURL 未配置 GRAFANA_BASE_URL → 无链接行
func TestFormatSummaryMessage_NoGrafanaURL(t *testing.T) {
	cfg.SummaryThreshold = 20
	cfg.GrafanaBaseURL = ""

	var alerts []Alert
	for i := 0; i < 25; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "warning",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1", "磁盘 - X", "85%"))
	}
	msg := formatSummaryMessage(alerts)

	if strings.Contains(msg, "查看详情") {
		t.Errorf("should not contain detail link when GRAFANA_BASE_URL is empty: %q", msg)
	}
	if strings.Contains(msg, "grafana.example.com") {
		t.Errorf("should not contain example URL: %q", msg)
	}
	// 其它字段应正常输出
	if !strings.Contains(msg, "🔴严重") && !strings.Contains(msg, "🟠警告") {
		t.Errorf("severity dist should still appear without grafana url: %q", msg)
	}
}

// TestFormatSummaryMessage_ExampleLines 告警摘要包含前 3 条样例
func TestFormatSummaryMessage_ExampleLines(t *testing.T) {
	cfg.SummaryThreshold = 20
	var alerts []Alert
	for i := 0; i < 25; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "warning",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1",
			"磁盘 - X", fmt.Sprintf("/data %d%%", 80+i%20)))
	}
	msg := formatSummaryMessage(alerts)

	// 应包含"告警摘要:" 标签
	if !strings.Contains(msg, "告警摘要:") {
		t.Errorf("missing '告警摘要:' label: %q", msg)
	}
	// 应包含至少 3 个 instance 样例
	bulletCount := strings.Count(msg, ">   • ")
	if bulletCount < 3 {
		t.Errorf("expected ≥3 example bullets, got %d: %q", bulletCount, msg)
	}
}

// TestBuildAlertingURL 链接生成与 URL encode
func TestBuildAlertingURL(t *testing.T) {
	cfg.GrafanaBaseURL = "https://grafana.example.com"
	defer func() { cfg.GrafanaBaseURL = "" }()

	// 磁盘告警跳转 Dashboard
	diskCases := map[string]string{
		"ARMDiskUsageHigh": "https://grafana.example.com/d/arm-disk-usage-over-95",
		"X86DiskUsageHigh": "https://grafana.example.com/d/x86-disk-usage-over-95",
	}
	for alertname, want := range diskCases {
		got := buildAlertingURL(alertname)
		if got != want {
			t.Errorf("buildAlertingURL(%q) = %q, want %q", alertname, got, want)
		}
	}

	// 其他告警默认跳转 Dashboard（alertname 转 kebab-case 作为 UID）
	alertCases := map[string]string{
		"DiskAlert":     "https://grafana.example.com/d/disk-alert",
		"ARM Server":    "https://grafana.example.com/d/arm server",
		"X86ServerDown": "https://grafana.example.com/d/x86-server-down",
	}
	for alertname, want := range alertCases {
		got := buildAlertingURL(alertname)
		if got != want {
			t.Errorf("buildAlertingURL(%q) = %q, want %q", alertname, got, want)
		}
	}
}

// TestBuildAlertingURL_Empty GrafanaBaseURL 为空 → 返回 ""
func TestBuildAlertingURL_Empty(t *testing.T) {
	cfg.GrafanaBaseURL = ""
	got := buildAlertingURL("DiskAlert")
	if got != "" {
		t.Errorf("expected empty string when GrafanaBaseURL=='', got %q", got)
	}
}

// TestBuildAlertingURL_TrailingSlash GrafanaBaseURL 带尾斜杠 → 正确处理
func TestBuildAlertingURL_TrailingSlash(t *testing.T) {
	cfg.GrafanaBaseURL = "https://grafana.example.com/"
	defer func() { cfg.GrafanaBaseURL = "" }()

	got := buildAlertingURL("DiskAlert")
	if strings.Contains(got, "//d/") {
		t.Errorf("expected single slash before /d/, got %q", got)
	}
	// 磁盘告警带尾斜杠也不应出现双斜杠
	gotARM := buildAlertingURL("ARMDiskUsageHigh")
	if strings.Contains(gotARM, "//d/") {
		t.Errorf("expected single slash before /d/, got %q", gotARM)
	}
}

// ---------------------------------------------------------------------------
// 模式切换 / shardAndSend
// ---------------------------------------------------------------------------

// TestShardOrSummary_Below 小于阈值 → 走明细
func TestShardOrSummary_Below(t *testing.T) {
	cfg.SummaryThreshold = 20
	cfg.MaxContentLen = 4096

	var alerts []Alert
	for i := 0; i < 15; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "warning",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1", "磁盘 - X", "85%"))
	}

	msgs := buildMessages(alerts)
	if len(msgs) == 0 {
		t.Fatalf("expected non-empty messages")
	}
	// 明细模式不输出"告警汇总（共"前缀
	for i, m := range msgs {
		if strings.Contains(m, "告警汇总（共") {
			t.Errorf("msg %d should be detail mode but contains summary header: %q", i+1, m)
		}
	}
}

// TestShardOrSummary_Above 超过阈值 → 走汇总
func TestShardOrSummary_Above(t *testing.T) {
	cfg.SummaryThreshold = 20
	cfg.MaxContentLen = 4096

	var alerts []Alert
	for i := 0; i < 30; i++ {
		alerts = append(alerts, makeAlert("DiskAlert", "warning",
			fmt.Sprintf("10.0.0.%d:9100", i), "dc1", "磁盘 - X", "85%"))
	}

	msgs := buildMessages(alerts)
	if len(msgs) == 0 {
		t.Fatalf("expected non-empty messages")
	}
	if !strings.Contains(msgs[0], "告警汇总（共 30 条") {
		t.Errorf("msg 0 should contain summary header, got: %q", firstFewLines(msgs[0], 3))
	}
}

// ---------------------------------------------------------------------------
// 既有保留功能
// ---------------------------------------------------------------------------

// TestSplitTextByLines_NoTruncate 行级拆分不带截断标记
func TestSplitTextByLines_NoTruncate(t *testing.T) {
	text := strings.Repeat("一行内容\n", 200)
	chunks := splitTextByLines(text, 300)
	for i, c := range chunks {
		if len(c) > 300 {
			t.Errorf("chunk %d exceeds 300: %d", i, len(c))
		}
		if strings.Contains(c, "[截断]") {
			t.Errorf("chunk %d contains truncation marker", i)
		}
	}
	joined := strings.Join(chunks, "\n")
	if !strings.Contains(joined, "一行内容") {
		t.Errorf("content lost after split")
	}
}

// TestDisplayDatacenter 机房代号到中文映射
func TestDisplayDatacenter(t *testing.T) {
	cases := map[string]string{
		"dc1":   "示例机房1",
		"dc2":   "示例机房2",
		"lab": "实验室",
		"xx1":   "xx1",
		"":      "",
	}
	for in, want := range cases {
		got := displayDatacenter(in)
		if got != want {
			t.Errorf("displayDatacenter(%q): got %q, want %q", in, got, want)
		}
	}
}

// TestFormatAlertText_DatacenterCN 详细告警的"机房:"字段应展示中文
func TestFormatAlertText_DatacenterCN(t *testing.T) {
	a := makeAlert("DiskAlert", "warning", "10.0.0.1:9100", "dc1", "磁盘 - X", "85%")
	text := formatAlertText(a)
	if !strings.Contains(text, "机房: 示例机房1") {
		t.Errorf("expected '机房: 示例机房1', got: %q", text)
	}
}

// TestUtf8SafeBound 不切断多字节字符
func TestUtf8SafeBound(t *testing.T) {
	s := "中文测试"
	b := utf8SafeBound(s, 5)
	if b != 3 && b != 6 {
		t.Errorf("expected utf8-safe bound 3 or 6, got %d", b)
	}
}

// firstLine 返回字符串第一行
func firstLine(s string) string {
	if idx := strings.Index(s, "\n"); idx >= 0 {
		return s[:idx]
	}
	return s
}

// firstFewLines 返回前 n 行
func firstFewLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
