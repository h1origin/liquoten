// Package antigravity 查询 Google Antigravity 订阅额度。
//
// 额度不在本地文件里：语言服务的配额缓存在内存中，会话 transcript 只有 token
// 计数、没有剩余额度，也看不到其他设备的用量。本 provider 因此不读 transcript，
// 也不读旧版 Gemini CLI 的 ~/.gemini/oauth_creds.json。
//
// 两条只读路径，都复用本机已经登录的 Antigravity / agy 身份，不另要 API Key：
//
//  1. Antigravity 或 agy 正在运行时，优先问本机 language server 的
//     RetrieveUserQuotaSummary。端口和 CSRF 来自
//     ~/.gemini/antigravity/daemon/hub_<port>.json，请求只发到回环地址。
//     同时存在多个活 hub 时，Antigravity.app 优先于 Gemini.app 的 agy --hub；
//     同一档里选用较新的 hub 文件。摘要为空时再退到 GetUserStatus（通常只有
//     5 小时窗口，周窗口可能不全）。
//  2. 本机接口不可用（应用关着，或本地调用失败）时，用钥匙串里已有的访问令牌
//     调用 Cloud Code：先 loadCodeAssist（ideType=ANTIGRAVITY）拿项目，再
//     retrieveUserQuotaSummary。令牌过期时最多跑一次 `agy models` 让官方客户端
//     自己续期，本进程不保存、不刷新、不记录令牌。
package antigravity

import (
	"context"
	"errors"
	"time"

	"github.com/h1origin/liquoten/internal/providers"
)

const Name = "antigravity"

const defaultTimeout = 20 * time.Second

// pollInterval 是 daemon 成功查询后的间隔。失败时 daemon 改按全局间隔重试，
// 手动刷新（RefreshNow / SIGUSR1）不受这个间隔限制。实际触发还有 ±10% 抖动。
const pollInterval = 15 * time.Minute

// cloudInterval 是应用关闭时重复请求 Cloud Code 的最短间隔。
// 本机 language server 不受这个间隔限制。手动刷新会清掉这份缓存。
const cloudInterval = 5 * time.Minute

func init() {
	providers.Register(Name, func(opts providers.Options) (providers.Provider, error) {
		return New(defaultHome(), opts), nil
	})
}

// Provider 查询 Antigravity 订阅额度。
type Provider struct {
	home       string
	now        func() time.Time
	timeout    time.Duration
	baseURLs   []string
	readLogin  func() (token string, expiry time.Time, err error)
	renew      func(context.Context) error
	cloudEvery time.Duration
	cloud      cloudClient
	local      rpcClient
	// pidAlive / pidCommand 供测试替换。为空时使用本机进程检查。
	// 命令行读取失败只降低分类信心，不丢弃 hub。
	pidAlive   func(pid int) bool
	pidCommand func(pid int) (string, error)

	cloudAt       time.Time
	cloudSections []providers.Section
	lastRenew     time.Time
	lastRenewErr  error
}

func defaultHome() string {
	return userHome()
}

// New 构造 provider。home 是用户主目录（hub 描述文件在其下的 .gemini/antigravity/daemon）。
func New(home string, opts providers.Options) *Provider {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	p := &Provider{
		home:       home,
		now:        time.Now,
		timeout:    timeout,
		baseURLs:   []string{dailyCloudCode, prodCloudCode},
		readLogin:  readKeychain,
		cloudEvery: cloudInterval,
		cloud:      cloudClient{timeout: timeout},
		local:      loopbackClient(),
		pidAlive:   processAlive,
		pidCommand: readProcessCommand,
	}
	return p
}

func (p *Provider) Name() string { return Name }

// PollInterval 成功时约每 15 分钟查一次。其它 provider 仍用全局间隔。
func (p *Provider) PollInterval() time.Duration { return pollInterval }

// RefreshNow 让下一次 Query 忽略 Cloud Code 缓存，并允许重新尝试续期。
func (p *Provider) RefreshNow() {
	p.cloudAt = time.Time{}
	p.cloudSections = nil
	p.lastRenew = time.Time{}
	p.lastRenewErr = nil
}

// Query 优先读正在运行的本机 language server；否则用已有登录查 Cloud Code。
func (p *Provider) Query(ctx context.Context) (providers.Balance, error) {
	now := p.now()
	bal := providers.Balance{Provider: Name, FetchedAt: now}

	localSecs, localErr := p.localQuota(ctx, now)
	if shown := geminiSections(localSecs); len(shown) > 0 {
		// 本机结果比 Cloud Code 缓存新；应用关掉后下一轮再向云端要。
		p.cloudAt = time.Time{}
		p.cloudSections = nil
		bal.Sections = shown
		return bal, nil
	}
	if secs, fetched, ok := p.cachedCloud(now); ok {
		if shown := geminiSections(secs); len(shown) > 0 {
			bal.Sections = shown
			bal.FetchedAt = fetched
			return bal, nil
		}
	}
	secs, err := p.fetchCloud(ctx, now)
	if err != nil {
		if len(localSecs) > 0 && errors.Is(err, errNoLogin) {
			return bal, errNoGemini
		}
		if errors.Is(err, errNoLogin) && localErr != nil {
			return bal, localErr
		}
		return bal, err
	}
	shown := geminiSections(secs)
	if len(shown) == 0 {
		p.cloudAt = time.Time{}
		p.cloudSections = nil
		return bal, errNoGemini
	}
	p.cloudSections = shown
	bal.Sections = shown
	return bal, nil
}

func (p *Provider) cachedCloud(now time.Time) ([]providers.Section, time.Time, bool) {
	if p.cloudAt.IsZero() || len(p.cloudSections) == 0 || now.Sub(p.cloudAt) >= p.cloudEvery {
		return nil, time.Time{}, false
	}
	out := make([]providers.Section, len(p.cloudSections))
	copy(out, p.cloudSections)
	return out, p.cloudAt, true
}

func (p *Provider) fetchCloud(ctx context.Context, now time.Time) ([]providers.Section, error) {
	secs, err := p.cloudOnce(ctx, now, true)
	if err != nil {
		return nil, err
	}
	p.cloudAt = now
	p.cloudSections = append([]providers.Section(nil), secs...)
	return secs, nil
}

func (p *Provider) cloudOnce(ctx context.Context, now time.Time, allowRenew bool) ([]providers.Section, error) {
	token, exp, err := p.readLogin()
	if err != nil || token == "" {
		return nil, errNoLogin
	}
	if !tokenExpired(exp, now) {
		secs, qerr := p.queryCloud(ctx, token)
		qerr = scrub(qerr, token)
		if qerr == nil {
			return secs, nil
		}
		if !errors.Is(qerr, errAuth) || !allowRenew {
			if errors.Is(qerr, errAuth) {
				return nil, errExpired
			}
			return nil, qerr
		}
	} else if !allowRenew {
		return nil, errExpired
	}
	if err := p.renewOnce(ctx, now); err != nil {
		return nil, errExpired
	}
	return p.cloudOnce(ctx, now, false)
}

func tokenExpired(exp, now time.Time) bool {
	return !exp.IsZero() && !exp.After(now.Add(time.Minute))
}

func (p *Provider) renewOnce(ctx context.Context, now time.Time) error {
	if !p.lastRenew.IsZero() && now.Sub(p.lastRenew) < p.cloudEvery {
		if p.lastRenewErr != nil {
			return p.lastRenewErr
		}
		return errExpired
	}
	p.lastRenew = now
	err := p.renewLogin(ctx)
	p.lastRenewErr = err
	return err
}

func (p *Provider) renewLogin(ctx context.Context) error {
	if p.renew != nil {
		return p.renew(ctx)
	}
	return renewWithAgy(ctx)
}
