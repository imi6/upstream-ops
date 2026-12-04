package sub2api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bejix/upstream-ops/backend/connector"
	"golang.org/x/crypto/pbkdf2"
)

type sub2APIKeySeal struct {
	Version int `json:"version"`
	KDF     struct {
		Algo       string `json:"algo"`
		Iterations int    `json:"iterations"`
		Salt       string `json:"salt"`
	} `json:"kdf"`
	Sealed string `json:"sealed"`
}

type sub2PasswordVerificationBlocked string

func (e sub2PasswordVerificationBlocked) Error() string { return string(e) }

func (e sub2PasswordVerificationBlocked) Unwrap() error {
	return connector.ErrAPIKeyPasswordVerificationBlocked
}

const (
	sub2PasswordInvalid     = sub2PasswordVerificationBlocked("上游账户密码错误")
	sub2PasswordRateLimited = sub2PasswordVerificationBlocked("上游密码验证次数过多，请稍后重试")
	sub2SessionUnauthorized = sub2PasswordVerificationBlocked("Sub2API 登录会话无效，请重新登录")
)

// RevealAPIKeyWithPassword 使用调用方提供的密码向上游申请授权并解密密钥。
func (c *Client) RevealAPIKeyWithPassword(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, id int64, password string) (*connector.APIKey, error) {
	if id <= 0 {
		return nil, errors.New("密钥 ID 无效")
	}
	if password == "" {
		return nil, errors.New("请输入上游账户密码")
	}
	if session == nil || session.AccessToken == "" {
		return nil, sub2PasswordVerificationBlocked("缺少 Sub2API 登录会话")
	}
	site, err := url.Parse(strings.TrimSpace(ch.SiteURL))
	if err != nil || site.Scheme != "https" || site.Hostname() == "" || site.User != nil || site.RawQuery != "" || site.ForceQuery || site.Fragment != "" {
		return nil, errors.New("Sub2API 密钥密码验证需要 HTTPS 站点地址")
	}
	base := strings.TrimRight(site.String(), "/")
	keyID := strconv.FormatInt(id, 10)

	var raw sub2APIKey
	if err := c.apiKeySealRequest(ctx, http.MethodGet, base+"/api/v1/keys/"+keyID, session.AccessToken, "", nil, &raw); err != nil {
		return nil, fmt.Errorf("读取 Sub2API 密钥详情失败：%w", err)
	}
	if raw.ID != id {
		return nil, errors.New("Sub2API 返回的密钥 ID 与请求不一致")
	}
	key := raw.toConnector()
	if key.Key != "" {
		return &key, nil
	}
	if raw.HasSealedSecret != nil && !*raw.HasSealedSecret {
		return nil, errors.New("Sub2API 仅提供该密钥的脱敏信息")
	}
	if raw.SealAuthFactor != "" && raw.SealAuthFactor != "password" {
		return nil, errors.New("请在 Sub2API 站点完成二次验证后查看密钥")
	}

	authBody, err := json.Marshal(map[string]string{"method": "password", "password": password})
	if err != nil {
		return nil, errors.New("无法构建 Sub2API 密钥验证请求")
	}
	defer clear(authBody)
	secretURL := base + "/api/v1/user/api-keys/" + keyID
	var authorization struct {
		Grant string `json:"grant"`
	}
	if err := c.apiKeySealRequest(ctx, http.MethodPost, secretURL+"/reveal-authorize", session.AccessToken, "", authBody, &authorization); err != nil {
		return nil, fmt.Errorf("验证 Sub2API 账户失败：%w", err)
	}
	if strings.TrimSpace(authorization.Grant) == "" {
		return nil, errors.New("Sub2API 未提供密钥查看授权")
	}

	var seal sub2APIKeySeal
	if err := c.apiKeySealRequest(ctx, http.MethodGet, secretURL+"/secret-seal", session.AccessToken, authorization.Grant, nil, &seal); err != nil {
		return nil, fmt.Errorf("读取 Sub2API 加密密钥失败：%w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key.Key, err = seal.decrypt(password)
	if err != nil {
		return nil, err
	}
	if prefix := strings.TrimSpace(raw.KeyPrefix); prefix != "" && !strings.HasPrefix(key.Key, prefix) {
		return nil, errors.New("Sub2API 加密副本与当前密钥不一致")
	}
	return &key, nil
}

func (c *Client) apiKeySealRequest(ctx context.Context, method, endpoint, accessToken, grant string, body []byte, target any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("无法构建上游请求")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", c.http.Header.Get("User-Agent"))
	req.Header.Set("Cache-Control", "no-store")
	if grant != "" {
		req.Header.Set("X-Reveal-Grant", grant)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}

	// 保留连接器配置的代理和超时，禁止携带验证信息跟随重定向。
	client := *c.http.GetClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("无法连接上游")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return sub2PasswordRateLimited
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return errors.New("上游返回了重定向")
	}
	const maxResponseSize = 1 << 20
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	defer clear(reply)
	if err != nil || len(reply) > maxResponseSize {
		if resp.StatusCode == http.StatusUnauthorized {
			return sub2SessionUnauthorized
		}
		return errors.New("无法读取上游响应")
	}
	var wrapped struct {
		Code   int             `json:"code"`
		Reason string          `json:"reason"`
		Data   json.RawMessage `json:"data"`
	}
	decodeErr := json.Unmarshal(reply, &wrapped)
	defer clear(wrapped.Data)
	switch {
	case decodeErr == nil && wrapped.Reason == "VERIFY_PASSWORD_INVALID":
		return sub2PasswordInvalid
	case decodeErr == nil && wrapped.Reason == "VERIFY_PASSWORD_RATE_LIMITED":
		return sub2PasswordRateLimited
	case resp.StatusCode == http.StatusUnauthorized:
		return sub2SessionUnauthorized
	}
	if decodeErr != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("上游返回 HTTP %d", resp.StatusCode)
		}
		return errors.New("上游响应格式无效")
	}
	switch wrapped.Reason {
	case "VERIFY_FACTOR_MISMATCH", "VERIFY_FACTOR_UNAVAILABLE":
		return errors.New("请在 Sub2API 站点使用该密钥绑定的验证方式查看")
	case "API_KEY_SECRET_NOT_FOUND":
		return errors.New("上游没有该密钥的加密副本")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || wrapped.Code != 0 {
		return fmt.Errorf("上游拒绝请求（HTTP %d，业务码 %d）", resp.StatusCode, wrapped.Code)
	}
	if len(wrapped.Data) == 0 || bytes.Equal(wrapped.Data, []byte("null")) || json.Unmarshal(wrapped.Data, target) != nil {
		return errors.New("上游响应缺少有效数据")
	}
	return nil
}

func (s sub2APIKeySeal) decrypt(password string) (string, error) {
	const iterations = 310000
	if s.Version != 1 || s.KDF.Algo != "PBKDF2-SHA256" || s.KDF.Iterations != iterations {
		return "", errors.New("Sub2API 加密密钥格式不受支持")
	}
	salt, err := decodeSub2SealBase64(s.KDF.Salt)
	if err != nil || len(salt) != 16 {
		return "", errors.New("Sub2API 加密密钥的盐值格式无效")
	}
	sealed, err := decodeSub2SealBase64(s.Sealed)
	if err != nil {
		return "", errors.New("Sub2API 加密密钥数据格式无效")
	}

	passwordBytes := []byte(password)
	defer clear(passwordBytes)
	derivedKey := pbkdf2.Key(passwordBytes, salt, iterations, 32, sha256.New)
	defer clear(derivedKey)
	block, err := aes.NewCipher(derivedKey)
	if err != nil {
		return "", errors.New("无法初始化 Sub2API 密钥解密")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", errors.New("无法初始化 Sub2API 密钥解密")
	}
	nonceSize := gcm.NonceSize()
	if len(sealed) <= nonceSize+gcm.Overhead() {
		return "", errors.New("Sub2API 加密密钥数据不完整")
	}
	plaintext, err := gcm.Open(nil, sealed[:nonceSize], sealed[nonceSize:], nil)
	if err != nil {
		return "", errors.New("无法用提供的密码解密 Sub2API 密钥")
	}
	defer clear(plaintext)
	if !utf8.Valid(plaintext) {
		return "", errors.New("Sub2API 解密后的密钥格式无效")
	}
	key := string(plaintext)
	if strings.TrimSpace(key) == "" || sub2MaskedAPIKey(key) {
		return "", errors.New("Sub2API 未返回完整密钥")
	}
	return key, nil
}

func decodeSub2SealBase64(value string) ([]byte, error) {
	if strings.HasSuffix(value, "=") {
		return base64.StdEncoding.DecodeString(value)
	}
	return base64.RawStdEncoding.DecodeString(value)
}
