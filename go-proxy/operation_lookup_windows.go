package main

import (
	"context"
	"database/sql"
	"errors"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The request key has the submission contract; the response is exactly the
// same receipt as get_operation. This tool never enters the executor catalog.
func operationLookupTool(index map[string]*definition) *mcp.Tool {
	return &mcp.Tool{
		Name:        "get_operation_by_request_id",
		Description: "Read an existing operation by its original request_id without dispatching a command",
		InputSchema: object{
			"type": "object", "additionalProperties": false, "required": []string{"request_id"},
			"properties": object{"request_id": index["execute_code_operation"].ValidationSchema.Properties["request_id"]},
		},
		OutputSchema: index["get_operation"].OutputSchema,
	}
}

// A local session sees the protected journal only through the credentialed
// adapter. Both directions require a verified endpoint and database before
// looking for a request key in a second journal.
func lookupByRequestID(ctx context.Context, name string, local *journal, route *dvcRoute, args object) (object, error) {
	key, _ := args["request_id"].(string)
	if n := utf8.RuneCountInString(key); n < 1 || n > 128 {
		return failure("invalid_request_id"), nil
	}
	if len(args) != 1 {
		return failure("invalid_params"), nil
	}
	if local == nil && route == nil || local != nil && local.db == nil {
		return failure("operation_store_unavailable"), nil
	}
	if route != nil {
		if route.h == nil || route.h.j == nil || route.h.j.db == nil {
			return failure("operation_store_unavailable"), nil
		}
		if route.name != name || local != nil && (route.h.registry == nil || route.h.registry.j != local) {
			return failure("operation_not_found"), nil
		}
		linked, err := route.lookupLocalJournal(ctx)
		if err != nil {
			return operationStoreFailure(err)
		}
		if local != nil && linked != local {
			return failure("operation_not_found"), nil
		}
		local = linked
	}
	var localID string
	if local != nil {
		err := local.db.QueryRowContext(ctx, "SELECT id FROM operations WHERE channel=? AND request_key=? AND internal_read=0", name, key).Scan(&localID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return operationStoreFailure(err)
		}
	}
	if route != nil {
		var remoteID string
		err := route.h.j.db.QueryRowContext(ctx, `SELECT id FROM operations JOIN dvc_delivery ON operation=id
			WHERE channel=? AND binding=? AND request_key=? AND internal_read=0`, name, route.binding, key).Scan(&remoteID)
		switch {
		case err == nil:
			// Two independent pre-upgrade journals can contain the same
			// key. A key alone cannot identify which operation to return.
			if localID != "" {
				return failure("request_conflict"), nil
			}
			return route.snapshotContext(ctx, remoteID), nil
		case !errors.Is(err, sql.ErrNoRows):
			return operationStoreFailure(err)
		}
	}
	if localID == "" {
		return failure("operation_not_found"), nil
	}
	return local.snapshotContext(ctx, name, localID)
}
