package session

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/suyuan32/simple-admin-common/config"
)

func TestLifecycle(t *testing.T) {
	addr := os.Getenv("SESSION_TEST_REDIS")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	db := redis.NewClient(&redis.Options{Addr: addr})
	defer db.Close()
	id := fmt.Sprintf("test-%d", time.Now().UnixNano())
	ctx := WithClient(t.Context(), Client{Browser: "Firefox"})
	end := time.Now().Add(time.Hour)
	start := func(ctx context.Context, id, token string) {
		ok, err := Save(ctx, db, id, token, fmt.Sprintf("60000:%d", end.UnixMilli()), time.Minute, end.UnixMilli())
		if err != nil || !ok {
			t.Fatal("save", err)
		}
	}
	check := func(id, token string, allowed bool) context.Context {
		t.Helper()
		req := httptest.NewRequestWithContext(context.WithValue(ctx, "sid", id), "GET", "/files", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		err := Check(db, req)
		if (err == nil) != allowed {
			t.Fatalf("allowed=%t, err=%v", allowed, err)
		}
		return req.Context()
	}
	start(ctx, id, "one")
	start(check(id, "one", true), id, "two")
	check(id, "one", false)
	check(id, "two", true)
	if err := Revoke(ctx, db, id, "sid:"+id, "logout", end); err != nil {
		t.Fatal(err)
	}
	check(id, "two", false)
	if db.HGet(ctx, InfoKey(id), "reason").Val() != "logout" {
		t.Fatal("missing reason")
	}
	start(ctx, "", id)
	check("", id, true)
	if err := db.Set(ctx, config.RedisTokenPrefix+id, "1", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	check("", id, false)
}
