package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorcon/rcon"
	"github.com/hpcloud/tail"
)

type Config struct {
	McLogPath    string
	McRconAddr   string
	McRconPass   string
	TShockLog    string
	TShockBase   string
	TShockToken  string
	ForwardTagMC string
	ForwardTagTR string
}

type RconPool struct {
	addr    string
	pass    string
	conn    *rcon.Conn
	mu      sync.Mutex
	maxAge  time.Duration
	lastUse time.Time
}

func NewRconPool(addr, pass string) *RconPool {
	return &RconPool{
		addr:   addr,
		pass:   pass,
		maxAge: 5 * time.Minute,
	}
}

func (p *RconPool) Execute(cmd string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// 如果连接不存在或太旧，重新连接
	now := time.Now()
	if p.conn == nil || now.Sub(p.lastUse) > p.maxAge {
		if p.conn != nil {
			p.conn.Close()
			p.conn = nil
		}

		var err error
		for i := 0; i < 3; i++ {
			p.conn, err = rcon.Dial(p.addr, p.pass)
			if err == nil {
				log.Printf("[RCON] connected to %s", p.addr)
				break
			}
			log.Printf("[RCON] retry %d: %v", i+1, err)
			time.Sleep(time.Second * time.Duration(i+1))
		}
		if err != nil {
			return "", fmt.Errorf("rcon dial failed after retries: %w", err)
		}
	}

	p.lastUse = now
	resp, err := p.conn.Execute(cmd)
	if err != nil {
		// 连接可能断了，置空等下次重连
		p.conn.Close()
		p.conn = nil
		return "", err
	}
	return resp, nil
}

func (p *RconPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != nil {
		p.conn.Close()
		p.conn = nil
	}
}

var rconPool *RconPool

func main() {
	cfg := loadConfig()
	log.Printf("MC log: %s", cfg.McLogPath)
	log.Printf("TShock log dir: %s", cfg.TShockLog)

	if cfg.McRconPass != "" {
		rconPool = NewRconPool(cfg.McRconAddr, cfg.McRconPass)
		defer rconPool.Close()
	}

	// 测试 TShock REST API 连接
	testTShockAPI(cfg)

	go follow(cfg.McLogPath, func(line string) {
		handleMcLine(cfg, line)
	})
	// TShock 日志监听：自动定位最新的日志文件
	go followTShockLatest(cfg)

	select {}
}

func testTShockAPI(cfg Config) {
	base := strings.TrimRight(cfg.TShockBase, "/")
	endpoint := base + "/v2/server/broadcast"
	log.Printf("[Test] Testing TShock API at: %s", endpoint)

	resp, err := http.Get(endpoint)
	if err != nil {
		log.Printf("[Test] Connection failed: %v", err)
		return
	}
	defer resp.Body.Close()
	log.Printf("[Test] Response status: %d", resp.StatusCode)
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		log.Printf("[Test] ✓ API endpoint is working")
	}
}

func loadConfig() Config {
	loadEnvFile(".env")
	return Config{
		McLogPath:    getenv("MC_LOG", "logs/latest.log"),
		McRconAddr:   getenv("MC_RCON_ADDR", "127.0.0.1:25575"),
		McRconPass:   getenv("MC_RCON_PASS", ""),
		TShockLog:    getenv("TSHOCK_LOG", "/root/terraria_server/tshock/logs/live.log"),
		TShockBase:   getenv("TSHOCK_API", "http://127.0.0.1:7878"),
		TShockToken:  getenv("TSHOCK_TOKEN", ""),
		ForwardTagMC: "[MC]",
		ForwardTagTR: "[TR]",
	}
}

func loadEnvFile(path string) {
	file, err := os.Open(path)
	if err != nil {
		log.Printf("[Config] .env file not found, using defaults: %v", err)
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		// 移除引号
		value = strings.Trim(value, `"`)
		value = strings.Trim(value, `'`)
		os.Setenv(key, value)
	}
	log.Println("[Config] .env file loaded successfully")
}

func follow(path string, handler func(line string)) {
	t, err := tail.TailFile(path, tail.Config{
		Follow:    true,
		ReOpen:    true,
		MustExist: true,
		Poll:      true,
	})
	if err != nil {
		log.Fatalf("tail error: %v", err)
	}

	for line := range t.Lines {
		if line == nil {
			continue
		}
		// 清理行末尾的空白符（包括 \r \n）
		handler(strings.TrimSpace(line.Text))
	}
}

func followTShockLatest(cfg Config) {
	logDir := cfg.TShockLog
	lastFile := ""

	for {
		// 每次都重新扫描目录找最新的日志文件
		latestFile := findLatestTShockLog(logDir)
		if latestFile == "" {
			log.Printf("[TShock] no log files found in %s, retry in 2s", logDir)
			time.Sleep(2 * time.Second)
			continue
		}

		// 如果是新的日志文件，开始监听
		if latestFile != lastFile {
			lastFile = latestFile
			log.Printf("[TShock] following %s", latestFile)

			// 在 goroutine 里监听这个文件
			t, err := tail.TailFile(latestFile, tail.Config{
				Follow:    true,
				ReOpen:    true,
				MustExist: false,
				Poll:      true,
			})
			if err != nil {
				log.Printf("[TShock] tail error: %v, retry in 2s", err)
				time.Sleep(2 * time.Second)
				continue
			}

			// 读取这个文件直到出现新的文件或出错
			go func(t *tail.Tail, file string) {
				for line := range t.Lines {
					if line == nil {
						continue
					}
					// 检查是否应该切换到新的文件
					newLatest := findLatestTShockLog(logDir)
					if newLatest != "" && newLatest != file {
						log.Printf("[TShock] new log file detected, switching")
						t.Stop()
						return
					}
					handleTShockLine(cfg, strings.TrimSpace(line.Text))
				}
			}(t, latestFile)
		}

		time.Sleep(5 * time.Second)
	}
}

func findLatestTShockLog(logDir string) string {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		log.Printf("[TShock] read dir error: %v", err)
		return ""
	}

	var latestFile string
	var latestTime time.Time

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !strings.HasSuffix(entry.Name(), ".log") {
			continue
		}

		// 获取文件的修改时间
		info, err := entry.Info()
		if err != nil {
			continue
		}

		if info.ModTime().After(latestTime) {
			latestTime = info.ModTime()
			latestFile = entry.Name()
		}
	}

	if latestFile != "" {
		return filepath.Join(logDir, latestFile)
	}
	return ""
}

var (
	// MC 日志格式: [17:19:23] [Async Chat Thread - #5/INFO]: [Not Secure] <lennyface> qweqwe
	mcChatRe = regexp.MustCompile(`^\[[\d:]+\]\s+\[[^\]]+\]:\s+.+<([^>]+)>\s+(.+)$`)
	// TR 日志格式: 广播: 玩家名: 消息
	trChatRe     = regexp.MustCompile(`广播:\s+([^:]+):\s+(.*)`)
	forwardTagRe = regexp.MustCompile(`^\[(MC|TR)\]`)
)

func handleMcLine(cfg Config, line string) {
	match := mcChatRe.FindStringSubmatch(line)
	if len(match) != 3 {
		// 调试：看是否正则匹配
		if strings.Contains(line, "<") && strings.Contains(line, ">") {
			log.Printf("[DEBUG] Line looks like chat but regex didn't match: %s", line)
		}
		return
	}
	player, msg := match[1], match[2]
	if shouldSkip(msg, cfg.ForwardTagMC, cfg.ForwardTagTR) {
		return
	}

	text := fmt.Sprintf("%s %s: %s", cfg.ForwardTagMC, player, msg)
	log.Printf("[MC] %s: %s -> sending to TShock", player, msg)
	if err := sendToTShock(cfg, text); err != nil {
		log.Printf("[ERROR] send to TShock failed: %v", err)
	}
}

func handleTShockLine(cfg Config, line string) {
	match := trChatRe.FindStringSubmatch(line)
	if len(match) != 3 {
		return
	}
	player, msg := match[1], match[2]
	// 跳过服务器消息（玩家名以 [ 开头表示是服务器操作）和已标记的消息
	if strings.HasPrefix(player, "[") || shouldSkip(msg, cfg.ForwardTagMC, cfg.ForwardTagTR) {
		return
	}

	text := fmt.Sprintf("%s %s: %s", cfg.ForwardTagTR, player, msg)
	log.Printf("[TR] %s: %s -> sending to MC", player, msg)
	if err := sendToMinecraft(cfg, text); err != nil {
		log.Printf("[ERROR] send to MC failed: %v", err)
	}
}

func shouldSkip(msg string, tags ...string) bool {
	msg = strings.TrimSpace(msg)
	if forwardTagRe.MatchString(msg) {
		return true
	}
	for _, tag := range tags {
		if strings.HasPrefix(msg, tag) {
			return true
		}
	}
	return false
}
func sendToTShock(cfg Config, text string) error {
	base := strings.TrimRight(cfg.TShockBase, "/")
	// GET 请求，使用 msg 参数
	params := url.Values{}
	params.Set("msg", text)
	if cfg.TShockToken != "" {
		params.Set("token", cfg.TShockToken)
	}
	endpoint := base + "/v2/server/broadcast?" + params.Encode()

	log.Printf("[TShock API] GET %s", endpoint)

	for i := 0; i < 3; i++ {
		resp, err := http.Get(endpoint)
		if err != nil {
			log.Printf("[TShock API] Retry %d: %v", i+1, err)
			time.Sleep(time.Second * time.Duration(i+1))
			continue
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)
		log.Printf("[TShock API] Response: %d (body: %s)", resp.StatusCode, string(body))

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			log.Printf("[TShock API] ✓ Success")
			return nil
		}
		log.Printf("[TShock API] Retrying...")
		time.Sleep(time.Second * time.Duration(i+1))
	}
	return fmt.Errorf("TShock API failed after retries")
}

func sendToMinecraft(cfg Config, text string) error {
	if cfg.McRconPass == "" {
		return fmt.Errorf("MC_RCON_PASS is empty")
	}
	if rconPool == nil {
		return fmt.Errorf("RCON pool not initialized")
	}

	msg := map[string]string{"text": text}
	jsonMsg, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = rconPool.Execute("tellraw @a " + string(jsonMsg))
	return err
}

func getenv(key, fallback string) string {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	return val
}
