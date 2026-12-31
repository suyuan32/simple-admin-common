// Package session manages opt-in, revocable JWT sessions after signature verification.
package session

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/suyuan32/simple-admin-common/config"
	"github.com/suyuan32/simple-admin-common/utils/jwt"
	"github.com/zeromicro/go-zero/core/errorx"
	"github.com/zeromicro/go-zero/core/logx"
)

type DigestKey struct{}

func Key(id string) string { return "session:v2:" + id }

// Hash the companion record to the same Redis Cluster slot as existing v2 sessions.
func InfoKey(id string) string { return "session:info:{" + Key(id) + "}" }

type Client struct {
	IP, Device, Browser string
	Renew               bool
}
type clientKey struct{}

func WithClient(ctx context.Context, c Client) context.Context {
	return context.WithValue(ctx, clientKey{}, c)
}
func ClientFrom(ctx context.Context) Client { c, _ := ctx.Value(clientKey{}).(Client); return c }

func reject(r *http.Request) error {
	logx.WithContext(r.Context()).Infow("session denied", logx.Field("user", r.Context().Value("userId")), logx.Field("tenant", r.Context().Value("jwtTenantId")), logx.Field("reason", "inactive"))
	return errorx.NewApiErrorWithoutMsg(http.StatusUnauthorized)
}

// Check validates the session associated with a verified JWT. Legacy tokens still require the blacklist and idle key.
func Check(rds redis.UniversalClient, r *http.Request) error {
	token := jwt.StripBearerPrefixFromToken(r.Header.Get("Authorization"))
	digest := sha256.Sum256([]byte(token))
	key := fmt.Sprintf("session:idle:%x", digest)
	prefix := ""
	info := key
	if sid, ok := r.Context().Value("sid").(string); ok && sid != "" {
		key = Key(sid)
		info = InfoKey(sid)
		prefix = fmt.Sprintf("%x|", digest)

	} else {
		blocked, err := rds.Get(r.Context(), config.RedisTokenPrefix+token).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return errorx.NewApiErrorWithoutMsg(http.StatusServiceUnavailable)
		}
		if blocked == "1" {
			return reject(r)
		}
	}
	// Re-arm only an existing session. Never recreate a timed-out key.
	const touch = `local v=redis.call('GET', KEYS[1])
 if not v then return 0 end
 if ARGV[2]~='' then
 if string.sub(v,1,65)~=ARGV[2] then return 0 end
 v=string.sub(v,66)
 end
 if v=='change' then return 2 end
 local idle,deadline=string.match(v,'^(%d+):(%d+)$')
 local ttl=math.min(tonumber(idle),tonumber(deadline)-tonumber(ARGV[1]))
 if ttl<=0 then return 0 end
 if ARGV[3]=='1' then return 1 end
 if ARGV[2]~='' and redis.call('EXISTS',KEYS[2])==1 then redis.call('HSET',KEYS[2],'last',ARGV[1]) end
 return redis.call('PEXPIRE',KEYS[1],ttl)`

	n, err := rds.Eval(r.Context(), touch, []string{key, info}, time.Now().UnixMilli(), prefix, r.Header.Get("X-Session-Passive") == "1").Int()
	if err != nil {
		return errorx.NewApiErrorWithoutMsg(http.StatusServiceUnavailable)
	}
	if n == 1 || (n == 2 && r.Method == http.MethodPost && r.URL.Path == "/user/change_password") {
		if prefix != "" {
			*r = *r.WithContext(context.WithValue(r.Context(), DigestKey{}, prefix))
		}
		return nil
	}
	return reject(r)
}

// Save creates a session once, or atomically rotates the verified token for the same session.
func Save(ctx context.Context, db redis.UniversalClient, sid, token, value string, ttl time.Duration, expires int64) (bool, error) {
	if ttl.Milliseconds() <= 0 {
		return false, nil
	}
	if sid == "" {
		return true, db.Set(ctx, fmt.Sprintf("session:idle:%x", sha256.Sum256([]byte(token))), value, ttl).Err()
	}
	previous := ""
	if ctx.Value("sid") == sid {
		previous, _ = ctx.Value(DigestKey{}).(string)
		if previous == "" {
			return false, nil
		}
	}
	const script = `local current=redis.call('GET',KEYS[1])
 if ARGV[1]=='' then
 if current then return 0 end
 redis.call('HSET',KEYS[2],'ip',ARGV[4],'device',ARGV[5],'browser',ARGV[6])
 redis.call('PEXPIRE',KEYS[2],ARGV[7])
 elseif not current or string.sub(current,1,65)~=ARGV[1] or string.sub(current,66)=='change' then return 0 end
 if redis.call('EXISTS',KEYS[2])==1 then redis.call('HSET',KEYS[2],'last',ARGV[8]) end
 redis.call('PSETEX',KEYS[1],ARGV[2],ARGV[3])
 return 1`
	c := ClientFrom(ctx)
	n, err := db.Eval(ctx, script, []string{Key(sid), InfoKey(sid)}, previous, ttl.Milliseconds(), fmt.Sprintf("%x|%s", sha256.Sum256([]byte(token)), value), c.IP, c.Device, c.Browser, max(1, expires-time.Now().UnixMilli()), time.Now().UnixMilli()).Int()
	return n == 1, err
}

func Revoke(ctx context.Context, db redis.UniversalClient, id, ref, reason string, expiry time.Time) error {
	ttl := time.Until(expiry)
	if ttl <= 0 {
		return nil
	}
	if ref == "sid:"+id {
		const script = `redis.call('PSETEX',KEYS[1],ARGV[1],'revoked')
 redis.call('HSETNX',KEYS[2],'reason',ARGV[2])
 redis.call('PEXPIRE',KEYS[2],ARGV[1])
 return 1`
		return db.Eval(ctx, script, []string{Key(id), InfoKey(id)}, max(1, ttl.Milliseconds()), reason).Err()
	}
	digest, ok := strings.CutPrefix(ref, "sha256:")
	if !ok {
		if err := db.Set(ctx, config.RedisTokenPrefix+ref, "1", ttl).Err(); err != nil {
			return err
		}
		digest = fmt.Sprintf("%x", sha256.Sum256([]byte(ref)))
	}
	return db.Del(ctx, "session:idle:"+digest).Err()
}
