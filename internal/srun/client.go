package srun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/128.0.0.0 Safari/537.36 Edg/128.0.0.0"
)

const (
	DefaultLoginIP       = "192.168.112.30"
	DefaultPortalIP      = "192.168.112.97"
	DefaultProbeTimeout  = 5 * time.Second
	DefaultStatusTimeout = 5 * time.Second
	requestTimeout       = 10 * time.Second
)

type Endpoints struct {
	LoginIP       string
	PortalIP      string
	ProbeTimeout  time.Duration
	StatusTimeout time.Duration
}

func (e Endpoints) Normalize() (Endpoints, error) {
	if e.StatusTimeout < 0 {
		return e, errors.New("status_timeout must be positive")
	}
	if e.StatusTimeout == 0 {
		e.StatusTimeout = DefaultStatusTimeout
	}
	if e.ProbeTimeout < 0 {
		return e, errors.New("probe_timeout must be positive")
	}
	if e.ProbeTimeout == 0 {
		e.ProbeTimeout = DefaultProbeTimeout
	}
	if e.LoginIP == "" {
		e.LoginIP = DefaultLoginIP
	}
	if e.PortalIP == "" {
		e.PortalIP = DefaultPortalIP
	}
	for _, entry := range []struct{ name, value string }{{"login_ip", e.LoginIP}, {"portal_ip", e.PortalIP}} {
		ip := net.ParseIP(entry.value)
		if ip == nil || ip.To4() == nil || strings.Contains(entry.value, ":") {
			return e, fmt.Errorf("%s must be an IPv4 address", entry.name)
		}
	}
	return e, nil
}

var ErrNoLoginHost = errors.New("no reachable srun login host")

var ipPattern = regexp.MustCompile(`((1\d{2}|25[0-5]|2[0-4]\d|[1-9]?\d)\.){3}(25[0-5]|2[0-4]\d|1\d{2}|[1-9]?\d)`)

type Auth struct {
	Username string `json:"username" yaml:"username"`
	Password string `json:"password" yaml:"password"`
}

type Logger interface {
	Logf(level string, format string, args ...any)
}

type noopLogger struct{}

func (noopLogger) Logf(string, string, ...any) {}

type Client struct {
	selected  *networkPath
	paths     []*networkPath
	logger    Logger
	rand      *rand.Rand
	endpoints Endpoints

	Host     string
	Username string
	Password string

	acid   int
	n      string
	vtype  string
	encVer string
}

type infoPayload struct {
	Username string `json:"username"`
	Password string `json:"password"`
	IP       string `json:"ip"`
	ACID     string `json:"acid"`
	EncVer   string `json:"enc_ver"`
}

type challengeResponse struct {
	Challenge string `json:"challenge"`
	Error     string `json:"error"`
	ErrorMsg  string `json:"error_msg"`
}

func NewClient(username, password string, logger Logger, policy InterfacePolicy, endpoints Endpoints) (*Client, error) {
	endpoints, err := endpoints.Normalize()
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = noopLogger{}
	}
	paths, err := policy.openPaths(endpoints, logger)
	if err != nil {
		return nil, err
	}
	return &Client{
		paths:     paths,
		logger:    logger,
		rand:      rand.New(rand.NewSource(time.Now().UnixNano())),
		Username:  username,
		Password:  password,
		endpoints: endpoints,
		n:         "200",
		vtype:     "1",
		encVer:    "srun_bx1",
	}, nil
}

func (c *Client) Close() {
	for _, p := range c.paths {
		p.httpClient.CloseIdleConnections()
	}
}

func (c *Client) get(ctx context.Context, path string, params url.Values) ([]byte, error) {
	if err := c.ensureHost(ctx); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return c.selected.getHost(ctx, c.Host, path, params)
}

func (c *networkPath) getHost(ctx context.Context, host, path string, params url.Values) ([]byte, error) {
	u, err := url.Parse(host + path)
	if err != nil {
		return nil, err
	}
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GET %s: HTTP %d", path, resp.StatusCode)
	}
	const maxBody = 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("GET %s: response exceeds %d bytes", path, maxBody)
	}
	return body, nil
}

func decodeJSONP(body []byte, callback string, out any) error {
	s := strings.TrimSpace(string(body))
	s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	prefix := callback + "("
	if strings.HasPrefix(s, prefix) && strings.HasSuffix(s, ")") {
		s = s[len(prefix) : len(s)-1]
	}
	return json.Unmarshal([]byte(s), out)
}

func nowMillis() int64 {
	return time.Now().UnixMilli()
}

func (c *Client) GetIP(ctx context.Context) (string, error) {
	if err := c.ensureHost(ctx); err != nil {
		return "", err
	}
	var lastErr error
	for i := 0; i < 3; i++ {
		body, err := c.get(ctx, "/srun_portal_pc", nil)
		if err != nil {
			lastErr = err
		} else if ip := ipPattern.FindString(string(body)); ip != "" {
			return ip, nil
		} else {
			lastErr = errors.New("portal page did not contain IP")
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	c.logger.Logf("ERROR", "Failed to get IP after 3 retries: %v", lastErr)
	return "", lastErr
}

func (c *Client) GetToken(ctx context.Context, ip string) (string, error) {
	callback := fmt.Sprintf("jQuery1124015280105355320628_%d", nowMillis())
	body, err := c.get(ctx, "/cgi-bin/get_challenge", url.Values{
		"callback": {callback},
		"username": {c.Username},
		"ip":       {ip},
		"_":        {fmt.Sprint(nowMillis())},
	})
	if err != nil {
		return "", err
	}

	var result challengeResponse
	if err := decodeJSONP(body, callback, &result); err != nil {
		return "", err
	}
	if result.Challenge == "" {
		if result.ErrorMsg != "" {
			return "", errors.New(result.ErrorMsg)
		}
		return "", errors.New("challenge is empty")
	}
	c.logger.Logf("DEBUG", "Received login challenge")
	return result.Challenge, nil
}

func (c *Client) getInfo(ip, token string) (string, error) {
	payload := infoPayload{
		Username: c.Username,
		Password: c.Password,
		IP:       ip,
		ACID:     fmt.Sprint(c.acid),
		EncVer:   c.encVer,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return "{SRBX1}" + customBase64Encode(xencode(raw, []byte(token))), nil
}

func (c *Client) getChecksum(ip, token, info string) string {
	checksum := token + c.Username
	checksum += token + hmacMD5(c.Password, token)
	checksum += token + fmt.Sprint(c.acid)
	checksum += token + ip
	checksum += token + c.n
	checksum += token + c.vtype
	checksum += token + info
	return sha1Hex(checksum)
}

func (c *Client) Login(ctx context.Context) (map[string]any, error) {
	ip, err := c.GetIP(ctx)
	if err != nil {
		return nil, err
	}
	token, err := c.GetToken(ctx, ip)
	if err != nil {
		return nil, err
	}
	info, err := c.getInfo(ip, token)
	if err != nil {
		return nil, err
	}
	checksum := c.getChecksum(ip, token, info)
	callback := fmt.Sprintf("jQuery1124015280105355320628_%d", nowMillis())
	device := devices[c.rand.Intn(len(devices))]

	body, err := c.get(ctx, "/cgi-bin/srun_portal", url.Values{
		"callback":     {callback},
		"action":       {"login"},
		"username":     {c.Username},
		"password":     {"{MD5}" + hmacMD5(c.Password, token)},
		"os":           {device[0]},
		"name":         {device[1]},
		"double_stack": {"0"},
		"chksum":       {checksum},
		"info":         {info},
		"ac_id":        {fmt.Sprint(c.acid)},
		"ip":           {ip},
		"n":            {c.n},
		"type":         {c.vtype},
		"_":            {fmt.Sprint(nowMillis())},
	})
	if err != nil {
		return nil, err
	}

	var result map[string]any
	if err := decodeJSONP(body, callback, &result); err != nil {
		return nil, err
	}

	if sucMsg := stringValue(result, "suc_msg"); sucMsg != "" {
		c.logger.Logf("INFO", "Login successful")
		return result, nil
	}

	errCode := stringValue(result, "error")
	errMsg := stringValue(result, "error_msg")
	c.logger.Logf("ERROR", "Login failed: code=%.80q", errCode)

	if strings.Contains(errMsg, "BAS") || strings.Contains(errMsg, "Nas") {
		c.logger.Logf("ERROR", "Invalid ac_id (current=%d), please check configuration", c.acid)
		return result, fmt.Errorf("login failed: invalid ac_id=%d", c.acid)
	}

	if strings.Contains(errMsg, "E2901") {
		return result, errors.New("login failed: invalid username or password (E2901)")
	}

	if strings.Contains(errMsg, "E2606") {
		return result, errors.New("login failed: account disabled (E2606)")
	}

	return result, fmt.Errorf("login failed: unexpected response code %.80q", errCode)
}

func (c *Client) Logout(ctx context.Context) (map[string]any, error) {
	status, err := c.Check(ctx)
	if err != nil {
		return nil, err
	}

	username := stringValue(status, "user_name")
	if username == "" {
		username = c.Username
	}
	ip := stringValue(status, "online_ip")
	if ip == "" {
		ip, err = c.GetIP(ctx)
		if err != nil {
			return nil, err
		}
	}

	callback := fmt.Sprintf("jQuery112405185119642573086_%d", nowMillis())
	t := time.Now().Unix()
	body, err := c.get(ctx, "/cgi-bin/rad_user_dm", url.Values{
		"callback": {callback},
		"username": {username},
		"ip":       {ip},
		"time":     {fmt.Sprint(t)},
		"unbind":   {"1"},
		"sign":     {sha1Hex(fmt.Sprintf("%d%s%s1%d", t, username, ip, t))},
		"_":        {fmt.Sprint(nowMillis())},
	})
	if err != nil {
		return nil, err
	}

	var result map[string]any
	if err := decodeJSONP(body, callback, &result); err != nil {
		return nil, err
	}
	c.logger.Logf("INFO", "Logout result: %.80q", stringValue(result, "error"))
	return result, nil
}

func (c *Client) Check(ctx context.Context) (map[string]any, error) {
	if err := c.ensureHost(ctx); err != nil {
		return nil, err
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, c.endpoints.StatusTimeout)
	defer cancel()
	result, err := c.selected.checkHost(ctx, c.Host)
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("status query %s elapsed=%v: %w", c.Host, elapsed, err)
	}
	if stringValue(result, "error") == "ok" {
		c.logger.Logf("INFO", "Status check: online elapsed=%v", elapsed)
	} else {
		c.logger.Logf("INFO", "Status check: not online elapsed=%v", elapsed)
	}
	return result, nil
}

func (c *networkPath) checkHost(ctx context.Context, host string) (map[string]any, error) {
	callback := fmt.Sprintf("jQuery112405185119642573086_%d", nowMillis())
	body, err := c.getHost(ctx, host, "/cgi-bin/rad_user_info", url.Values{
		"callback": {callback},
		"_":        {fmt.Sprint(nowMillis())},
	})
	if err != nil {
		return nil, err
	}

	var result map[string]any
	if err := decodeJSONP(body, callback, &result); err != nil {
		return nil, fmt.Errorf("invalid SRun status response from %s: %w", host, err)
	}
	if value, ok := result["error"].(string); !ok || strings.TrimSpace(value) == "" {
		return nil, fmt.Errorf("invalid SRun status response from %s: missing error string", host)
	}
	return result, nil
}

func stringValue(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}
