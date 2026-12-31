// Package audit emits structured metadata through the existing logx writer.
package audit

import (
	"context"
	"errors"

	"github.com/gofrs/uuid/v5"
	"github.com/zeromicro/go-zero/core/errorx"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/rest/enum"
	"google.golang.org/grpc/status"
)

func logger(ctx context.Context) logx.Logger {
	actor, _ := ctx.Value("userId").(string)
	delegated, _ := ctx.Value("delegatedBy").(string)
	if delegated != "" {
		return logx.WithContext(ctx).WithFields(logx.Field("tenant", ctx.Value(enum.TenantIdCtxKey)), logx.Field("actor", delegated), logx.Field("effectiveUser", actor), logx.Field("delegationSid", ctx.Value("sid")))
	}
	return logx.WithContext(ctx).WithFields(logx.Field("tenant", ctx.Value(enum.TenantIdCtxKey)), logx.Field("actor", actor))
}

// Reject accidental request structs and unvalidated strings from API inputs.
func resourceID(value any) any {
	switch v := value.(type) {
	case int, int32, int64, uint, uint32, uint64, []uint64, uuid.UUID:
		return v
	case *uint64:
		if v != nil {
			return *v
		}
	case *string:
		if v != nil {
			return resourceID(*v)
		}
	case string:
		if id, err := uuid.FromString(v); err == nil {
			return id.String()
		}
	case []string:
		ids := make([]string, 0, len(v))
		for _, raw := range v {
			if id, err := uuid.FromString(raw); err == nil {
				ids = append(ids, id.String())
			}
		}
		return ids
	}
	return nil
}

// Record accepts a constant action and resource IDs only. Error text and
// request payloads may include secrets and are never serialized.
func Record(ctx context.Context, action string, target any, err error) {
	result, reason := "success", 0
	if err != nil {
		result = "error"
		var api *errorx.ApiError
		var code *errorx.CodeError
		switch {
		case errors.As(err, &api):
			reason = api.Code
		case errors.As(err, &code):
			reason = code.Code
		default:
			reason = int(status.Code(err))
		}
	}
	logger(ctx).Infow("audit", logx.Field("event", action), logx.Field("target", resourceID(target)), logx.Field("result", result), logx.Field("reason", reason))
}

// Track is a deferred Record for functions with a named error result.
// Pass a pointer to the result, e.g. defer audit.Track(ctx,"role.update",id,&err).
func Track(ctx context.Context, action string, target any, err *error) {
	if p := recover(); p != nil {
		Record(ctx, action, target, errors.New("panic"))
		panic(p)
	}
	Record(ctx, action, target, *err)
}
