package engine

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The two durable request namespaces predate this contract. Do not combine
// them or change their stored hashes: old requests must never launch again
// merely because the implementation was refactored.
type requestNamespace uint8

const (
	processRequests requestNamespace = iota
	rpcRequests
)

var ErrRequestConflict = errors.New("request_id reused with different or unverifiable launch intent; inspect existing job")

func normalizeRequestID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if len(id) > 128 {
		return "", errors.New("request_id 长度不能超过 128 字符")
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("request_id 包含无效控制字符")
		}
	}
	return id, nil
}

// Legacy library RPC keys are opaque and allow up to 256 bytes. Preserve
// their exact spelling so an upgrade cannot bypass an existing tombstone.
func validateRPCRequestID(id string) error {
	if len(id) > 256 {
		return errors.New("invalid request id")
	}
	return nil
}

func taskHash(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }
func processFingerprint(spec Spec) (string, error) {
	raw, e := json.Marshal(spec)
	if e != nil {
		return "", e
	}
	return taskHash(raw), nil
}

// InvocationFingerprint preserves the existing sha256: prefixed RPC hash.
func InvocationFingerprint(value any) string {
	raw, _ := json.Marshal(value)
	return "sha256:" + taskHash(raw)
}

type requestReader interface{ QueryRow(string, ...any) *sql.Row }

func lookupRequest(q requestReader, space requestNamespace, actor, id, fingerprint string) (string, error) {
	if id == "" {
		return "", nil
	}
	query := "SELECT job_id,fingerprint FROM idempotency_keys WHERE actor=? AND request_id=?"
	if space == rpcRequests {
		query = "SELECT id,fingerprint FROM mcp_jobs WHERE actor=? AND request_id=?"
	}
	var job, old string
	e := q.QueryRow(query, actor, id).Scan(&job, &old)
	if errors.Is(e, sql.ErrNoRows) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	if old == "" || old != fingerprint {
		return "", ErrRequestConflict
	}
	return job, nil
}

// Unscoped administrator is the only owner bypass. Delegated transport
// principals may manage their own tasks, never the endpoint owner's tasks.
func (p Principal) IsOwner() bool { return p.Admin && !p.Delegated }
func (p Principal) OwnsTask(actor, node string) bool {
	return p.AllowsNode(node) && (p.IsOwner() || p.Name == actor)
}

// Local shell tasks retain the existing workspace-sharing semantics;
// delegated shell tasks and RPC tasks remain actor-isolated.
func (p Principal) AllowsProcessTask(actor, node, workspace string) bool {
	return p.AllowsNode(node) && (!p.Delegated || p.Name == actor) && p.Allows(workspace)
}
