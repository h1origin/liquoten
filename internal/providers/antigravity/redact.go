package antigravity

import (
	"errors"
	"regexp"
	"strings"
)

// tokenRE 匹配访问令牌和钥匙串封装，避免它们出现在日志或 state.json 的 error 字段里。
var tokenRE = regexp.MustCompile(`(?i)\bbearer\s+\S+|ya29\.[0-9A-Za-z._~+/-]+|go-keyring-base64:[A-Za-z0-9+/=]+`)

func scrub(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range secrets {
		if len(s) < 8 {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[redacted]")
	}
	msg = tokenRE.ReplaceAllString(msg, "[redacted]")
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}
