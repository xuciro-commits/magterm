package engine

import "database/sql"

// One storage projection for complete messages. Delivery, history and owner
// views differ in their predicates, not the representation of a message.
const collabMessageColumns = `id, thread_id, reply_to_id, replied_by_id, hop, from_kind, from_actor, from_worker, from_role,
	to_actor, to_worker, to_cwd, kind, body, created_at, expires_at, state, inflight_worker, inflight_seq, inflight_at,
	delivered_worker, delivered_seq, delivered_at, replied_at, acknowledged_at, ack_required, transport_seen`

func scanCollabMessage(row interface{ Scan(...any) error }) (CollabMessage, error) {
	var m CollabMessage
	err := row.Scan(&m.ID, &m.ThreadID, &m.ReplyToID, &m.RepliedByID, &m.Hop, &m.FromKind, &m.FromActor, &m.FromWorker, &m.FromRole,
		&m.ToActor, &m.ToWorker, &m.ToCwd, &m.Kind, &m.Body, &m.CreatedAt, &m.ExpiresAt, &m.State,
		&m.InflightWorker, &m.InflightSeq, &m.InflightAt, &m.DeliveredWorker, &m.DeliveredSeq, &m.DeliveredAt, &m.RepliedAt, &m.AcknowledgedAt,
		&m.AckRequired, &m.TransportSeen)
	return m, err
}

type collabMessagePage struct {
	messages []CollabMessage
	hasMore  bool
}

// A page never truncates a body. A first large message is accepted in explicit
// reads, while automatic delivery excludes it in the SQL predicate. The cursor
// always belongs to the last included message, never the look-ahead row.
func readCollabMessagePage(rows *sql.Rows, limit, byteBudget int) (collabMessagePage, error) {
	defer rows.Close()
	page := collabMessagePage{messages: make([]CollabMessage, 0, min(limit, 32))}
	bytes := 0
	for rows.Next() {
		m, err := scanCollabMessage(rows)
		if err != nil {
			return collabMessagePage{}, err
		}
		if len(page.messages) >= limit || (len(page.messages) > 0 && bytes+len(m.Body) > byteBudget) {
			page.hasMore = true
			break
		}
		page.messages = append(page.messages, m)
		bytes += len(m.Body)
	}
	if err := rows.Err(); err != nil {
		return collabMessagePage{}, err
	}
	return page, nil
}
