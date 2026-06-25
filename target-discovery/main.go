package main

import (
	"bytes"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// ---------------------------------------------------------------------------
// 配置
// ---------------------------------------------------------------------------

type Config struct {
	DeviceAPIURL     string
	DeviceAPIToken   string // 静态 token（旧方式，向后兼容）
	DeviceAPITimeout time.Duration
	DCName           string
	DCLabel          string
	ARMGroupCount    int
	CacheTTL         time.Duration
	ListenPort       string

	// 认证服务登录配置
	AuthURL        string // 登录接口地址
	AuthUser       string // 登录用户名
	AuthPassword   string // 登录密码
	AuthAreaCode   string // 区域编码
	TokenExpireMin int    // Token 缓存过期时间（分钟），默认 110 分钟

	// x86 兜底配置
	X86FallbackFile string // x86 静态目标文件路径（API 无 x86 设备时兜底）

	// 告警规则管理配置
	RulesDir      string // 规则文件目录，同时挂载给 vmalert
	GrafanaURL    string // Grafana 地址，用于拉取规则导出
	GrafanaToken  string // Grafana API token（Bearer）
}

func loadConfig() Config {
	cacheTTL := envInt("CACHE_TTL_SECONDS", 25)
	refreshInterval := envInt("TARGETS_REFRESH_INTERVAL_SECONDS", 30)
	// 缓存 TTL 比刷新间隔少 5 秒，留出余量
	if cacheTTL >= refreshInterval {
		cacheTTL = refreshInterval - 5
	}
	if cacheTTL < 5 {
		cacheTTL = 5
	}

	return Config{
		DeviceAPIURL:     os.Getenv("DEVICE_API_URL"),
		DeviceAPIToken:   os.Getenv("DEVICE_API_TOKEN"),
		DeviceAPITimeout: time.Duration(envInt("DEVICE_API_TIMEOUT", 10)) * time.Second,
		DCName:           os.Getenv("DC_NAME"),
		DCLabel:          os.Getenv("DC_LABEL"),
		ARMGroupCount:    envInt("ARM_GROUP_COUNT", 5),
		CacheTTL:         time.Duration(cacheTTL) * time.Second,
		ListenPort:       envStr("LISTEN_PORT", "8080"),

		AuthURL:        os.Getenv("AUTH_URL"),
		AuthUser:       os.Getenv("AUTH_USER"),
		AuthPassword:   os.Getenv("AUTH_PASSWORD"),
		AuthAreaCode:   os.Getenv("AUTH_AREA_CODE"),
		TokenExpireMin: envInt("TOKEN_EXPIRE_MINUTES", 110),

		X86FallbackFile: envStr("X86_FALLBACK_FILE", "/etc/target-discovery/targets-x86.json"),

		RulesDir:     envStr("RULES_DIR", "/etc/vmalert/rules"),
		GrafanaURL:   os.Getenv("GRAFANA_URL"),
		GrafanaToken: os.Getenv("GRAFANA_TOKEN"),
	}
}

func envStr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

// ---------------------------------------------------------------------------
// Token 管理器（登录获取 xToken，带缓存）
// ---------------------------------------------------------------------------

type TokenManager struct {
	mu          sync.RWMutex
	token       string
	expiresAt   time.Time
	cfg         Config
	httpClient  *http.Client
}

type LoginRequest struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	AreaCode string `json:"areaCode"`
}

type LoginResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		AccessToken string `json:"access_token"`
	} `json:"data"`
}

func NewTokenManager(cfg Config) *TokenManager {
	return &TokenManager{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

// GetToken 获取有效的 xToken，过期前使用缓存
func (tm *TokenManager) GetToken() (string, error) {
	// 快速路径：缓存有效
	tm.mu.RLock()
	if tm.token != "" && time.Now().Before(tm.expiresAt) {
		token := tm.token
		tm.mu.RUnlock()
		return token, nil
	}
	tm.mu.RUnlock()

	// 慢路径：需要重新登录
	return tm.refreshToken()
}

// refreshToken 登录获取新 xToken
func (tm *TokenManager) refreshToken() (string, error) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	// 双检锁：可能其他 goroutine 已经刷新了
	if tm.token != "" && time.Now().Before(tm.expiresAt) {
		return tm.token, nil
	}

	if tm.cfg.AuthURL == "" {
		return "", fmt.Errorf("AUTH_URL is not configured")
	}

	// 构建登录请求
	loginBody := LoginRequest{
		Name:     tm.cfg.AuthUser,
		Password: tm.cfg.AuthPassword,
		AreaCode: tm.cfg.AuthAreaCode,
	}
	bodyBytes, err := json.Marshal(loginBody)
	if err != nil {
		return "", fmt.Errorf("marshal login body: %w", err)
	}

	log.Printf("Requesting xToken from %s", tm.cfg.AuthURL)

	req, err := http.NewRequest("POST", tm.cfg.AuthURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("create login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := tm.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("login request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("login returned status %d", resp.StatusCode)
	}

	var loginResp LoginResponse
	if err := json.NewDecoder(resp.Body).Decode(&loginResp); err != nil {
		return "", fmt.Errorf("decode login response: %w", err)
	}

	if loginResp.Code != 0 {
		return "", fmt.Errorf("login failed: code=%d, msg=%s", loginResp.Code, loginResp.Msg)
	}

	xToken := loginResp.Data.AccessToken
	if xToken == "" {
		return "", fmt.Errorf("login succeeded but no access_token in response (code=%d, msg=%s)", loginResp.Code, loginResp.Msg)
	}

	// 缓存 token
	expireDuration := time.Duration(tm.cfg.TokenExpireMin) * time.Minute
	tm.token = xToken
	tm.expiresAt = time.Now().Add(expireDuration)

	log.Printf("xToken acquired, will expire in %d minutes", tm.cfg.TokenExpireMin)

	return xToken, nil
}

// Invalidate 使 token 缓存失效，强制下次重新登录
func (tm *TokenManager) Invalidate() {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.token = ""
	tm.expiresAt = time.Time{}
	log.Println("xToken cache invalidated")
}

// ---------------------------------------------------------------------------
// 设备管理 API 响应结构
// ---------------------------------------------------------------------------

type APIResponse struct {
	Code int      `json:"code"`
	Msg  string   `json:"msg"`
	Data []Device `json:"data"`
}

type Device struct {
	IP     string            `json:"ip"`
	Port   int               `json:"port"`
	Type   string            `json:"type"`
	Labels map[string]string `json:"labels,omitempty"`
}

// ---------------------------------------------------------------------------
// Prometheus file_sd 格式
// ---------------------------------------------------------------------------

type FileSDTarget struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// ---------------------------------------------------------------------------
// 缓存
// ---------------------------------------------------------------------------

type DeviceCache struct {
	mu        sync.RWMutex
	data      []Device
	expiresAt time.Time
	ttl       time.Duration
}

func NewDeviceCache(ttl time.Duration) *DeviceCache {
	return &DeviceCache{ttl: ttl}
}

func (c *DeviceCache) Get() []Device {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.data != nil && time.Now().Before(c.expiresAt) {
		return c.data
	}
	return nil
}

func (c *DeviceCache) Set(data []Device) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = data
	c.expiresAt = time.Now().Add(c.ttl)
}

func (c *DeviceCache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = nil
	c.expiresAt = time.Time{}
}

// ---------------------------------------------------------------------------
// 设备管理 API 调用
// ---------------------------------------------------------------------------

var httpClient = &http.Client{}

func fetchDevicesFromAPI(cfg Config, token string) ([]Device, error) {
	if cfg.DeviceAPIURL == "" {
		return nil, fmt.Errorf("DEVICE_API_URL is not configured")
	}

	req, err := http.NewRequest("GET", cfg.DeviceAPIURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// 使用 xToken（优先）或静态 DeviceAPIToken
	authToken := token
	if authToken == "" {
		authToken = cfg.DeviceAPIToken
	}
	if authToken != "" {
		req.Header.Set("X-Token", authToken)
	}
	// 注意：不在代码中追加 dc/type 参数，由 DEVICE_API_URL 完整指定

	client := &http.Client{Timeout: cfg.DeviceAPITimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// 401 可能是 token 过期，返回特定错误让调用方重试
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("unauthorized (token may have expired)")
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	var apiResp APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	if apiResp.Code != 0 {
		return nil, fmt.Errorf("device API error: code=%d, msg=%s", apiResp.Code, apiResp.Msg)
	}

	return apiResp.Data, nil
}

func getDevices(cfg Config, cache *DeviceCache, tokenMgr *TokenManager) ([]Device, error) {
	if cached := cache.Get(); cached != nil {
		return cached, nil
	}

	log.Printf("Cache miss, fetching devices from API: %s", cfg.DeviceAPIURL)

	// 获取 token（优先使用 xToken，回退到静态 token）
	token := ""
	if tokenMgr != nil && cfg.AuthURL != "" {
		var err error
		token, err = tokenMgr.GetToken()
		if err != nil {
			log.Printf("Failed to get xToken: %s, falling back to static token", err)
		}
	}

	data, err := fetchDevicesFromAPI(cfg, token)
	if err != nil {
		// 如果是 401 且使用了 xToken，尝试刷新 token 后重试一次
		if token != "" && tokenMgr != nil {
			log.Printf("API request failed (%s), invalidating token and retrying", err)
			tokenMgr.Invalidate()
			token, err = tokenMgr.GetToken()
			if err == nil {
				data, err = fetchDevicesFromAPI(cfg, token)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	cache.Set(data)

	// 统计
	x86Count, armCount := 0, 0
	for _, d := range data {
		switch d.Type {
		case "x86":
			x86Count++
		case "arm":
			armCount++
		}
	}
	log.Printf("Fetched %d devices (x86=%d, arm=%d)", len(data), x86Count, armCount)

	return data, nil
}

// ---------------------------------------------------------------------------
// 分组逻辑
// ---------------------------------------------------------------------------

// ipHashGroup 对 IP 地址做 MD5 hash，与分组数量取模，返回分组编号 (1-based)
func ipHashGroup(ip string, groupCount int) int {
	h := md5.Sum([]byte(ip))
	// 取前 16 个 hex 字符转为大整数，取模
	hexStr := fmt.Sprintf("%x", h)[:16]
	bigInt := new(big.Int)
	bigInt.SetString(hexStr, 16)
	groupCountBig := big.NewInt(int64(groupCount))
	result := new(big.Int).Mod(bigInt, groupCountBig)
	return int(result.Int64()) + 1
}

// buildFileSDTargets 将设备列表转换为 Prometheus file_sd 格式
func buildFileSDTargets(devices []Device, deviceType string, group int, armGroupCount int) []FileSDTarget {
	targets := make([]string, 0)
	for _, d := range devices {
		if d.Type != deviceType {
			continue
		}
		// ARM 设备按 IP hash 分组
		if deviceType == "arm" && ipHashGroup(d.IP, armGroupCount) != group {
			continue
		}
		port := d.Port
		if port == 0 {
			port = 9100
		}
		targets = append(targets, fmt.Sprintf("%s:%d", d.IP, port))
	}

	if len(targets) == 0 {
		return nil
	}

	labels := map[string]string{"project": "example-project"}
	if deviceType == "x86" {
		labels["job"] = "x86-01"
	} else {
		labels["job"] = fmt.Sprintf("arm-%02d", group)
	}

	// 合并 API 返回的额外 labels（同组设备共享）
	for _, d := range devices {
		if d.Type == deviceType && d.Labels != nil {
			for k, v := range d.Labels {
				labels[k] = v
			}
			break
		}
	}

	return []FileSDTarget{{Targets: targets, Labels: labels}}
}

// ---------------------------------------------------------------------------
// x86 静态文件兜底
// ---------------------------------------------------------------------------

// loadX86Fallback 从静态 JSON 文件加载 x86 targets（Prometheus file_sd 格式）
func loadX86Fallback(filePath string) []FileSDTarget {
	if filePath == "" {
		return nil
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		log.Printf("X86 fallback file not found: %s (%s)", filePath, err)
		return nil
	}

	var targets []FileSDTarget
	if err := json.Unmarshal(data, &targets); err != nil {
		log.Printf("X86 fallback file parse error: %s (%s)", filePath, err)
		return nil
	}

	log.Printf("Loaded %d x86 target groups from fallback file: %s", len(targets), filePath)
	return targets
}

// ---------------------------------------------------------------------------
// HTTP 处理
// ---------------------------------------------------------------------------

var (
	cfg      Config
	cache    *DeviceCache
	tokenMgr *TokenManager
)

func handleTargetsX86(w http.ResponseWriter, r *http.Request) {
	// 尝试从 API 获取 x86 设备
	data, err := getDevices(cfg, cache, tokenMgr)
	if err == nil && data != nil {
		x86Targets := buildFileSDTargets(data, "x86", 0, cfg.ARMGroupCount)
		if len(x86Targets) > 0 {
			writeFileSD(w, x86Targets)
			return
		}
	}

	if err != nil {
		log.Printf("API fetch failed for x86 targets: %s", err)
	} else {
		log.Printf("API returned no x86 devices, using fallback file")
	}

	// API 无 x86 设备或请求失败，使用静态文件兜底
	fallback := loadX86Fallback(cfg.X86FallbackFile)
	if len(fallback) > 0 {
		writeFileSD(w, fallback)
		return
	}

	// 兜底也没有，返回空列表
	writeFileSD(w, nil)
}

func handleTargetsARM(w http.ResponseWriter, r *http.Request) {
	// 从 URL path 中提取 group 编号: /api/targets/arm-{group}
	path := r.URL.Path
	prefix := "/api/targets/arm-"
	if !strings.HasPrefix(path, prefix) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	groupStr := strings.TrimPrefix(path, prefix)
	group, err := strconv.Atoi(groupStr)
	if err != nil || group < 1 || group > cfg.ARMGroupCount {
		http.Error(w, fmt.Sprintf("group must be 1-%d", cfg.ARMGroupCount), http.StatusBadRequest)
		return
	}

	data, err := getDevices(cfg, cache, tokenMgr)
	if err != nil {
		log.Printf("Failed to get devices: %s", err)
		http.Error(w, fmt.Sprintf("upstream error: %s", err), http.StatusBadGateway)
		return
	}
	writeFileSD(w, buildFileSDTargets(data, "arm", group, cfg.ARMGroupCount))
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	apiConfigured := cfg.DeviceAPIURL != ""
	authConfigured := cfg.AuthURL != ""
	status := "ok"
	if !apiConfigured {
		status = "degraded"
	}

	tokenStatus := "none"
	if authConfigured && tokenMgr != nil {
		tokenMgr.mu.RLock()
		if tokenMgr.token != "" && time.Now().Before(tokenMgr.expiresAt) {
			tokenStatus = "valid"
		} else if tokenMgr.token != "" {
			tokenStatus = "expired"
		}
		tokenMgr.mu.RUnlock()
	}

	writeJSON(w, map[string]interface{}{
		"status":                status,
		"device_api_configured": apiConfigured,
		"auth_configured":       authConfigured,
		"token_status":          tokenStatus,
		"dc_name":              cfg.DCName,
		"arm_group_count":      cfg.ARMGroupCount,
	})
}

func handleCacheInvalidate(w http.ResponseWriter, r *http.Request) {
	cache.Invalidate()
	if tokenMgr != nil {
		tokenMgr.Invalidate()
	}
	writeJSON(w, map[string]string{"status": "ok", "message": "Cache and token invalidated"})
}

func writeFileSD(w http.ResponseWriter, targets []FileSDTarget) {
	w.Header().Set("Content-Type", "application/json")
	if targets == nil {
		targets = []FileSDTarget{}
	}
	json.NewEncoder(w).Encode(targets)
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// ---------------------------------------------------------------------------
// 主函数
// ---------------------------------------------------------------------------

func main() {
	cfg = loadConfig()
	cache = NewDeviceCache(cfg.CacheTTL)

	// 初始化 Token 管理器
	if cfg.AuthURL != "" {
		tokenMgr = NewTokenManager(cfg)
		log.Println("Token manager enabled (xToken login)")
	} else {
		log.Println("Token manager disabled (no AUTH_URL configured, using static token if set)")
	}

	log.Println("target-discovery starting")
	log.Printf("  DEVICE_API_URL: %s", orEmpty(cfg.DeviceAPIURL, "(not set)"))
	log.Printf("  DC_NAME: %s", orEmpty(cfg.DCName, "(not set)"))
	log.Printf("  ARM_GROUP_COUNT: %d", cfg.ARMGroupCount)
	log.Printf("  CACHE_TTL: %s", cfg.CacheTTL)
	log.Printf("  LISTEN_PORT: %s", cfg.ListenPort)
	log.Printf("  X86_FALLBACK_FILE: %s", orEmpty(cfg.X86FallbackFile, "(not set)"))
	log.Printf("  RULES_DIR: %s", cfg.RulesDir)
	log.Printf("  GRAFANA_URL: %s", orEmpty(cfg.GrafanaURL, "(not set)"))
	if tokenMgr != nil {
		log.Printf("  AUTH_URL: %s", cfg.AuthURL)
		log.Printf("  AUTH_USER: %s", cfg.AuthUser)
		log.Printf("  AUTH_AREA_CODE: %s", cfg.AuthAreaCode)
		log.Printf("  TOKEN_EXPIRE_MINUTES: %d", cfg.TokenExpireMin)
	}

	// 初始化规则存储：从磁盘加载已有规则文件
	ruleStore = newRuleStore(cfg.RulesDir)
	log.Printf("Rule store initialized with %d groups from %s", ruleStore.count(), cfg.RulesDir)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/targets/x86", handleTargetsX86)
	// 为每个 ARM group 注册独立路由，避免 Go 版本兼容问题
	for g := 1; g <= cfg.ARMGroupCount; g++ {
		path := fmt.Sprintf("/api/targets/arm-%d", g)
		mux.HandleFunc("GET "+path, handleTargetsARM)
	}
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("POST /cache/invalidate", handleCacheInvalidate)

	// 规则管理 API
	mux.HandleFunc("GET /api/rules/list", handleRulesList)
	mux.HandleFunc("GET /api/rules/", handleRulesGet)
	mux.HandleFunc("POST /api/rules/sync-grafana", handleRulesSyncGrafana)
	mux.HandleFunc("POST /api/rules/", handleRulesUpsert)
	mux.HandleFunc("DELETE /api/rules/", handleRulesDelete)

	addr := ":" + cfg.ListenPort
	log.Printf("Listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

func orEmpty(val, fallback string) string {
	if val != "" {
		return val
	}
	return fallback
}

// ---------------------------------------------------------------------------
// 规则管理 — 数据结构
// ---------------------------------------------------------------------------

// vmalert / Prometheus 规则格式
type VMRuleFile struct {
	Groups []VMRuleGroup `yaml:"groups"`
}

type VMRuleGroup struct {
	Name  string   `yaml:"name"`
	Rules []VMRule `yaml:"rules"`
}

type VMRule struct {
	Alert       string            `yaml:"alert,omitempty"`
	Expr        string            `yaml:"expr"`
	For         string            `yaml:"for,omitempty"`
	Labels      map[string]string `yaml:"labels,omitempty"`
	Annotations map[string]string `yaml:"annotations,omitempty"`
}

// Grafana provisioning 导出格式
type GrafanaExport struct {
	APIVersion int             `yaml:"apiVersion"`
	Groups     []GrafanaGroup  `yaml:"groups"`
}

type GrafanaGroup struct {
	OrgID    int           `yaml:"orgId"`
	Name     string        `yaml:"name"`
	Folder   string        `yaml:"folder"`
	Interval string        `yaml:"interval"`
	Rules    []GrafanaRule `yaml:"rules"`
}

type GrafanaRule struct {
	UID         string            `yaml:"uid"`
	Title       string            `yaml:"title"`
	Condition   string            `yaml:"condition"`
	For         string            `yaml:"for"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
	Data        []GrafanaQuery    `yaml:"data"`
}

type GrafanaQuery struct {
	RefID         string                 `yaml:"refId"`
	DatasourceUID string                 `yaml:"datasourceUid"`
	Model         map[string]interface{} `yaml:"model"`
}

// ---------------------------------------------------------------------------
// 规则存储（内存 + 文件双写）
// ---------------------------------------------------------------------------

var ruleStore *RuleStore

// 保留名：与规则管理 API 自身路由冲突的名字，不能作为 group 文件名
var reservedRuleNames = map[string]bool{
	"":             true,
	"list":         true,
	"sync-grafana": true,
}

// 规则 sync-grafana 写入时统一加的前缀，避免覆盖手工维护的规则文件
const grafanaSyncPrefix = "grafana-"

// validateRuleName 校验 group 名是否合法。
// 只允许字母/数字/横线/下划线/点；不允许路径分隔符、相对路径片段和保留名。
func validateRuleName(name string) error {
	if reservedRuleNames[name] {
		return fmt.Errorf("group name %q is empty or reserved", name)
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return fmt.Errorf("group name %q contains illegal characters", name)
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return fmt.Errorf("group name %q contains illegal character %q", name, r)
	}
	return nil
}

type RuleStore struct {
	mu       sync.RWMutex
	groups   map[string]string // group-name -> yaml content
	rulesDir string
}

func newRuleStore(rulesDir string) *RuleStore {
	rs := &RuleStore{
		groups:   make(map[string]string),
		rulesDir: rulesDir,
	}
	rs.loadFromDisk()
	return rs
}

// loadFromDisk 启动时扫描规则目录，加载所有 .yml 文件
func (rs *RuleStore) loadFromDisk() {
	if rs.rulesDir == "" {
		return
	}
	pattern := filepath.Join(rs.rulesDir, "*.yml")
	files, err := filepath.Glob(pattern)
	if err != nil || len(files) == 0 {
		log.Printf("No existing rule files found in %s", rs.rulesDir)
		return
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			log.Printf("Failed to read rule file %s: %v", f, err)
			continue
		}
		name := strings.TrimSuffix(filepath.Base(f), ".yml")
		rs.groups[name] = string(data)
		log.Printf("Loaded rule group %q from %s", name, f)
	}
}

// writeToDisk 将规则内容原子地写入对应的 yml 文件
// 先写入同目录下的临时文件，然后 rename 替换，避免 vmalert 读到截断中的半截 YAML
func (rs *RuleStore) writeToDisk(name, content string) error {
	if rs.rulesDir == "" {
		return nil
	}
	if err := os.MkdirAll(rs.rulesDir, 0755); err != nil {
		return fmt.Errorf("create rules dir: %w", err)
	}
	path := filepath.Join(rs.rulesDir, name+".yml")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0644); err != nil {
		return fmt.Errorf("write rule file %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		// 失败则尽量清理临时文件
		_ = os.Remove(tmp)
		return fmt.Errorf("rename rule file %s -> %s: %w", tmp, path, err)
	}
	log.Printf("Rule group %q written to %s", name, path)
	return nil
}

// deleteFromDisk 删除对应的 yml 文件
func (rs *RuleStore) deleteFromDisk(name string) error {
	if rs.rulesDir == "" {
		return nil
	}
	path := filepath.Join(rs.rulesDir, name+".yml")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete rule file %s: %w", path, err)
	}
	log.Printf("Rule file deleted: %s", path)
	return nil
}

func (rs *RuleStore) count() int {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return len(rs.groups)
}

func (rs *RuleStore) get(name string) (string, bool) {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	v, ok := rs.groups[name]
	return v, ok
}

// upsert 同时写内存和磁盘
func (rs *RuleStore) upsert(name, content string) error {
	if err := rs.writeToDisk(name, content); err != nil {
		return err
	}
	rs.mu.Lock()
	rs.groups[name] = content
	rs.mu.Unlock()
	return nil
}

// delete 同时删内存和磁盘。先删磁盘成功再删内存，避免内存清空但 yml 还在导致重启又被加载
func (rs *RuleStore) delete(name string) (bool, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if _, ok := rs.groups[name]; !ok {
		return false, nil
	}
	if err := rs.deleteFromDisk(name); err != nil {
		return true, err
	}
	delete(rs.groups, name)
	return true, nil
}

func (rs *RuleStore) list() []map[string]interface{} {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	keys := make([]string, 0, len(rs.groups))
	for k := range rs.groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	result := make([]map[string]interface{}, 0, len(keys))
	for _, k := range keys {
		result = append(result, map[string]interface{}{
			"name":  k,
			"bytes": len(rs.groups[k]),
			"file":  filepath.Join(rs.rulesDir, k+".yml"),
		})
	}
	return result
}

// ---------------------------------------------------------------------------
// 规则 HTTP Handlers
// ---------------------------------------------------------------------------

// GET /api/rules/list
func handleRulesList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{
		"groups":    ruleStore.list(),
		"total":     ruleStore.count(),
		"rules_dir": cfg.RulesDir,
	})
}

// GET /api/rules/{group}
func handleRulesGet(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/rules/")
	if err := validateRuleName(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	content, ok := ruleStore.get(name)
	if !ok {
		http.Error(w, "group not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, content)
}

// POST /api/rules/{group} — body: vmalert YAML
const maxRuleBodyBytes = 512 * 1024

func handleRulesUpsert(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/rules/")
	if err := validateRuleName(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// 提前拒绝超大请求体，避免静默截断
	if r.ContentLength > maxRuleBodyBytes {
		http.Error(w, fmt.Sprintf("request body too large (%d > %d)", r.ContentLength, maxRuleBodyBytes), http.StatusRequestEntityTooLarge)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRuleBodyBytes+1))
	if err != nil || len(body) == 0 {
		http.Error(w, "empty or unreadable body", http.StatusBadRequest)
		return
	}
	if len(body) > maxRuleBodyBytes {
		http.Error(w, fmt.Sprintf("request body too large (> %d bytes)", maxRuleBodyBytes), http.StatusRequestEntityTooLarge)
		return
	}
	// 基本 YAML 语法校验
	var check VMRuleFile
	if err := yaml.Unmarshal(body, &check); err != nil {
		http.Error(w, fmt.Sprintf("invalid YAML: %v", err), http.StatusBadRequest)
		return
	}
	if err := ruleStore.upsert(name, string(body)); err != nil {
		http.Error(w, fmt.Sprintf("write failed: %v", err), http.StatusInternalServerError)
		return
	}
	log.Printf("Rule group %q upserted via API (%d bytes)", name, len(body))
	writeJSON(w, map[string]string{"status": "ok", "group": name})
}

// DELETE /api/rules/{group}
func handleRulesDelete(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/rules/")
	if err := validateRuleName(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ok, err := ruleStore.delete(name)
	if err != nil {
		http.Error(w, fmt.Sprintf("delete failed: %v", err), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "group not found", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]string{"status": "ok", "group": name})
}

// POST /api/rules/sync-grafana — 从 Grafana 拉取规则并转换写入
func handleRulesSyncGrafana(w http.ResponseWriter, r *http.Request) {
	if cfg.GrafanaURL == "" {
		http.Error(w, "GRAFANA_URL not configured", http.StatusServiceUnavailable)
		return
	}
	result, err := syncFromGrafana()
	if err != nil {
		log.Printf("Grafana sync failed: %v", err)
		http.Error(w, fmt.Sprintf("sync failed: %v", err), http.StatusInternalServerError)
		return
	}
	log.Printf("Grafana sync: %d groups synced", len(result))
	writeJSON(w, map[string]interface{}{"status": "ok", "synced": result})
}

// ---------------------------------------------------------------------------
// Grafana → vmalert 格式转换器
// ---------------------------------------------------------------------------

// syncFromGrafana 拉取 Grafana provisioning 导出并转换为 vmalert 规则文件
func syncFromGrafana() ([]string, error) {
	exportURL := strings.TrimRight(cfg.GrafanaURL, "/") + "/api/v1/provisioning/alert-rules/export?format=yaml"

	req, err := http.NewRequest("GET", exportURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	if cfg.GrafanaToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.GrafanaToken)
	}

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch grafana rules: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("grafana returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var export GrafanaExport
	if err := yaml.Unmarshal(body, &export); err != nil {
		return nil, fmt.Errorf("parse grafana export: %w", err)
	}

	var synced []string
	for _, gg := range export.Groups {
		vmGroup, err := convertGrafanaGroup(gg)
		if err != nil {
			log.Printf("Skip Grafana group %q: %v", gg.Name, err)
			continue
		}
		vmFile := VMRuleFile{Groups: []VMRuleGroup{vmGroup}}
		out, err := yaml.Marshal(vmFile)
		if err != nil {
			log.Printf("Marshal group %q failed: %v", gg.Name, err)
			continue
		}
		// 用 Grafana group name 转为合法文件名（空格→横线，小写），并加 grafana- 前缀
		// 防止覆盖手工维护的规则文件（如 arm-down.yml / x86-disk.yml）
		groupName, err := sanitizeName(gg.Name)
		if err != nil {
			log.Printf("Skip Grafana group %q: %v", gg.Name, err)
			continue
		}
		groupName = grafanaSyncPrefix + groupName
		if err := ruleStore.upsert(groupName, string(out)); err != nil {
			log.Printf("Write group %q failed: %v", groupName, err)
			continue
		}
		synced = append(synced, groupName)
	}
	return synced, nil
}

// convertGrafanaGroup 将一个 Grafana 规则组转为 vmalert 规则组
func convertGrafanaGroup(gg GrafanaGroup) (VMRuleGroup, error) {
	vmg := VMRuleGroup{Name: gg.Name}
	for _, gr := range gg.Rules {
		vmr, err := convertGrafanaRule(gr)
		if err != nil {
			log.Printf("  Skip rule %q: %v", gr.Title, err)
			continue
		}
		vmg.Rules = append(vmg.Rules, vmr)
	}
	if len(vmg.Rules) == 0 {
		return VMRuleGroup{}, fmt.Errorf("no convertible rules in group")
	}
	return vmg, nil
}

// convertGrafanaRule 将单条 Grafana 规则转为 vmalert 规则
// 支持：classic_conditions 和 reduce+threshold 两种 pipeline
func convertGrafanaRule(gr GrafanaRule) (VMRule, error) {
	// 按 refId 索引所有 query 步骤
	byRef := make(map[string]GrafanaQuery, len(gr.Data))
	for _, q := range gr.Data {
		byRef[q.RefID] = q
	}

	expr, err := extractExpr(gr.Condition, byRef)
	if err != nil {
		return VMRule{}, fmt.Errorf("extract expr: %w", err)
	}

	return VMRule{
		Alert:       gr.Title,
		Expr:        expr,
		For:         gr.For,
		Labels:      gr.Labels,
		Annotations: translateAnnotations(gr.Annotations),
	}, nil
}

// extractExpr 从 Grafana data pipeline 还原 PromQL 表达式
func extractExpr(conditionRef string, byRef map[string]GrafanaQuery) (string, error) {
	// 1. 找到最终条件步骤
	condStep, ok := byRef[conditionRef]
	if !ok {
		return "", fmt.Errorf("condition refId %q not found", conditionRef)
	}

	model := condStep.Model

	// 2. classic_conditions 类型：阈值内嵌在同一步骤
	if t, _ := model["type"].(string); t == "classic_conditions" {
		return extractClassicConditions(condStep, byRef)
	}

	// 3. threshold 类型：找上游 reduce → PromQL
	if t, _ := model["type"].(string); t == "threshold" {
		return extractThreshold(condStep, byRef)
	}

	// 4. 兜底：条件步骤本身就是 PromQL（直接查询型）
	if expr, _ := model["expr"].(string); expr != "" {
		return expr, nil
	}

	return "", fmt.Errorf("unsupported condition type in refId %q", conditionRef)
}

// extractClassicConditions 处理 classic_conditions 类型
func extractClassicConditions(step GrafanaQuery, byRef map[string]GrafanaQuery) (string, error) {
	model := step.Model
	conditions, _ := model["conditions"].([]interface{})
	if len(conditions) == 0 {
		return "", fmt.Errorf("classic_conditions: no conditions")
	}
	cond, _ := conditions[0].(map[string]interface{})

	// 找原始 PromQL 步骤
	queryParams, _ := cond["query"].(map[string]interface{})
	params, _ := queryParams["params"].([]interface{})
	if len(params) == 0 {
		return "", fmt.Errorf("classic_conditions: missing query params")
	}
	srcRef, _ := params[0].(string)
	srcStep, ok := byRef[srcRef]
	if !ok {
		return "", fmt.Errorf("classic_conditions: source refId %q not found", srcRef)
	}
	promQL, _ := srcStep.Model["expr"].(string)
	if promQL == "" {
		return "", fmt.Errorf("classic_conditions: source step has no expr")
	}

	// 提取阈值和操作符
	evaluator, _ := cond["evaluator"].(map[string]interface{})
	op := grafanaEvalToOp(evaluator)
	thresholdParams, _ := evaluator["params"].([]interface{})
	if len(thresholdParams) == 0 {
		return promQL, nil
	}
	threshold := fmt.Sprintf("%v", thresholdParams[0])
	return fmt.Sprintf("%s %s %s", promQL, op, threshold), nil
}

// extractThreshold 处理 reduce + threshold 两步 pipeline
func extractThreshold(thresholdStep GrafanaQuery, byRef map[string]GrafanaQuery) (string, error) {
	model := thresholdStep.Model

	// 找上游 refId（reduce 步骤）
	upstreamRef, _ := model["expression"].(string)
	if upstreamRef == "" {
		return "", fmt.Errorf("threshold: missing expression (upstream refId)")
	}

	// 跳过 reduce 步骤，找真正的 PromQL 步骤
	promQL := ""
	cur := upstreamRef
	for i := 0; i < 5; i++ { // 最多向上追溯 5 层
		step, ok := byRef[cur]
		if !ok {
			break
		}
		if step.DatasourceUID != "__expr__" && step.DatasourceUID != "-100" {
			promQL, _ = step.Model["expr"].(string)
			break
		}
		// 继续向上
		nextRef, _ := step.Model["expression"].(string)
		if nextRef == "" {
			break
		}
		cur = nextRef
	}
	if promQL == "" {
		return "", fmt.Errorf("threshold: cannot find PromQL source")
	}

	// 提取阈值
	conditions, _ := model["conditions"].([]interface{})
	if len(conditions) == 0 {
		return promQL, nil
	}
	cond, _ := conditions[0].(map[string]interface{})
	evaluator, _ := cond["evaluator"].(map[string]interface{})
	op := grafanaEvalToOp(evaluator)
	params, _ := evaluator["params"].([]interface{})
	if len(params) == 0 {
		return promQL, nil
	}
	threshold := fmt.Sprintf("%v", params[0])
	return fmt.Sprintf("%s %s %s", promQL, op, threshold), nil
}

// grafanaEvalToOp 将 Grafana evaluator type 转为 PromQL 操作符
func grafanaEvalToOp(evaluator map[string]interface{}) string {
	t, _ := evaluator["type"].(string)
	switch t {
	case "gt":
		return ">"
	case "lt":
		return "<"
	case "gte":
		return ">="
	case "lte":
		return "<="
	case "within_range":
		return ">"
	case "outside_range":
		return "<"
	default:
		return "=="
	}
}

// translateAnnotations 将 Grafana 注解模板语法转为 Prometheus / vmalert 语法
// Grafana 的 {{ $values.X }} 引用具体步骤产出的标量，vmalert 只暴露 {{ $value }}
// 这里统一把 $values.X 替换为 $value（值会保留，引用 ref 丢失，但不会渲染出无效字面量）
func translateAnnotations(annotations map[string]string) map[string]string {
	if len(annotations) == 0 {
		return annotations
	}
	result := make(map[string]string, len(annotations))
	// 匹配 $values.<ident>，比如 $values.B / $values.B0 / $values.threshold
	valuesRef := regexp.MustCompile(`\$values\.[A-Za-z_][A-Za-z0-9_]*`)
	for k, v := range annotations {
		v = valuesRef.ReplaceAllString(v, "$$value")
		result[k] = v
	}
	return result
}

// sanitizeName 将 Grafana group name 转为合法文件名；空结果返回错误
func sanitizeName(name string) (string, error) {
	name = strings.ToLower(name)
	name = strings.ReplaceAll(name, " ", "-")
	// 只保留字母、数字、横线、下划线
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "", fmt.Errorf("name %q sanitizes to empty string", name)
	}
	return out, nil
}

