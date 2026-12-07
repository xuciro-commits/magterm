package engine

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// ReadAXObservation lets a submitter read back its own record in full. Other
// clients see the reviewable report and triage status only; sanitized traces and
// gateway identity details stay with the submitter and the owner.
func (s *Store) ReadAXObservation(ctx context.Context, p Principal, id string) (AXObservation, error) {
	if s == nil || s.DB == nil || (strings.TrimSpace(p.Name) == "" && !p.IsOwner()) {
		return AXObservation{}, WithEffect(ErrDenied, EffectNone)
	}
	seq, err := ParseAXObservationID(id)
	if err != nil {
		return AXObservation{}, WithEffect(err, EffectNone)
	}
	o, err := scanAXObservation(s.DB.QueryRowContext(ctx, "SELECT "+axSelectCols+" FROM ax_observations WHERE seq=?", seq))
	if errors.Is(err, sql.ErrNoRows) {
		return AXObservation{}, WithEffect(ErrNotFound, EffectNone)
	}
	if err != nil {
		return AXObservation{}, err
	}
	if p.IsOwner() || o.GatewayContext.Actor == p.Name {
		return o, nil
	}
	o.SanitizedTraces = AXTraceWindow{TrustLevel: o.SanitizedTraces.TrustLevel, WindowS: o.SanitizedTraces.WindowS, Calls: []AXTraceEntry{}}
	o.GatewayContext = AXGatewayContext{
		TrustLevel:     o.GatewayContext.TrustLevel,
		ProductVersion: o.GatewayContext.ProductVersion,
		Actor:          o.GatewayContext.Actor,
		IdentityKind:   o.GatewayContext.IdentityKind,
	}
	return o, nil
}
