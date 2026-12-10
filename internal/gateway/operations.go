package gateway

import (
	"encoding/json"
	"strings"
	"sync"

	"magterm/internal/capability"
	"magterm/internal/engine"
)

type operationSpec struct{ key, title, terms, example string }

type operationContract struct {
	Key      string         `json:"key"`
	ReadOnly bool           `json:"read_only"`
	Schema   map[string]any `json:"input_schema"`
	Aliases  []string       `json:"help_aliases,omitempty"`
	Route    string         `json:"route"`
}

var catalogHelp []operationSpec

func init() {
	ownerOperations = buildOwnerOperations()
	issueOperations = buildIssueOperations()
	catalogOperations = buildCatalogOperations()
	nodeOperations = buildNodeOperations()
	sessionOperations = buildSessionOperations()
	buildPrimitiveOperations()
	catalogHelp = append(catalogHelp, memoHelpEntries()...)
	for _, op := range issueOperations {
		catalogHelp = append(catalogHelp, op.help)
	}
	catalogHelp = append(catalogHelp, collabHelpEntries()...)
	catalogHelp = append(catalogHelp, ownerHelpEntries()...)
	catalogHelp = append(catalogHelp, catalogHelpEntries()...)
	catalogHelp = append(catalogHelp, nodeHelpEntries()...)
	catalogHelp = append(catalogHelp, sessionHelpEntries()...)
	catalogHelp = append(catalogHelp, feedbackHelp)
	catalogHelp = append(catalogHelp, primitiveHelpEntries()...)
}

var helpIndex = sync.OnceValue(func() map[string]int {
	out := make(map[string]int, len(catalogHelp))
	for i, h := range catalogHelp {
		if _, exists := out[h.key]; exists {
			panic("duplicate operation: " + h.key)
		}
		out[h.key] = i
	}
	return out
})

func helpVisible(s *engine.Store, p, fresh engine.Principal, key string) bool {
	switch {
	case key == "collab.checkin":
		return p.AllowsNode("local") && fresh.AllowsNode("local")
	case strings.HasPrefix(key, "collab."):
		return p.AllowsNode("local") && fresh.AllowsNode("local") &&
			(fresh.Admin || (fresh.AllowsCollab() && capabilityShell(s, fresh)))
	case strings.HasPrefix(key, "human."), strings.HasPrefix(key, "glass."):
		return p.AllowsNode("local") && fresh.AllowsNode("local") && capabilityShell(s, fresh)
	default:
		return true
	}
}

var helpProjection = sync.OnceValue(func() []catalogItem {
	out := make([]catalogItem, len(catalogHelp))
	for i, h := range catalogHelp {
		call, _, _ := strings.Cut(h.example, " — ")
		out[i] = capability.PrepareCatalogItem(catalogItem{Kind: "help", ID: h.key, Title: h.title, Call: call, Terms: h.terms, Layer: discoveryLayer("help", h.key)})
	}
	return out
})

func helpItem(i int) catalogItem { return helpProjection()[i] }

func staticHelp(s *engine.Store, p engine.Principal, r catalogRequest) (ToolReply, bool, error) {
	if r.Kind != "" && r.Kind != "help" {
		return ToolReply{}, false, nil
	}
	key := strings.ToLower(strings.TrimSpace(r.Query))
	if r.Action == "inspect" {
		key = r.ID
	}
	i, exact := helpIndex()[key]
	if r.Node != "" && (!exact || helpItem(i).Layer != "foundation") {
		return ToolReply{}, false, nil
	}
	if r.Action == "inspect" && !exact || r.Action == "search" && !exact && r.Kind != "help" {
		return ToolReply{}, false, nil
	}
	if p.Delegated {
		return ToolReply{}, true, engine.ErrDenied
	}
	fresh, err := s.CurrentPrincipal(p)
	if err != nil {
		return ToolReply{}, true, err
	}
	if r.Node != "" && (!p.AllowsNode(r.Node) || !fresh.AllowsNode(r.Node) || !capabilityShell(s, fresh)) {
		return ToolReply{}, true, engine.ErrDenied
	}
	if r.Action == "inspect" {
		if !helpVisible(s, p, fresh, key) {
			return ToolReply{}, true, engine.ErrNotFound
		}
		h := catalogHelp[i]
		if op, ok := registeredContractByHelp(h.key); ok {
			return ToolReply{Text: h.example, Structured: map[string]any{"id": h.key, "canonical_id": op.Key, "input_schema": op.Schema, "read_only": op.ReadOnly}}, true, nil
		}
		return ToolReply{Text: h.example}, true, nil
	}
	var items []catalogItem
	scope := "help"
	if exact {
		scope = "exact"
		if helpVisible(s, p, fresh, key) {
			items = append(items, helpItem(i))
		}
	} else {
		collab := helpVisible(s, p, fresh, "collab.self")
		human := helpVisible(s, p, fresh, "human.ask")
		for i, h := range catalogHelp {
			if strings.HasPrefix(h.key, "collab.") && !collab || (strings.HasPrefix(h.key, "human.") || strings.HasPrefix(h.key, "glass.")) && !human {
				continue
			}
			items = append(items, helpItem(i))
		}
	}
	page, err := catalogPaginate(r, catalogRank(items, r.Query), map[string]int{"help": len(items)}, "complete", 0)
	if err != nil {
		return ToolReply{}, true, err
	}
	page.Scope = scope
	b, _ := json.Marshal(page)
	return ToolReply{Text: string(b) + "\nCall directly using call; inspect for details."}, true, nil
}

var registeredContractList = sync.OnceValue(func() []operationContract {
	ops := append(append(collabContracts(), ownerContracts()...), catalogContracts()...)
	ops = append(ops, nodeContracts()...)
	for _, op := range memoOperations {
		ops = append(ops, operationContract{Key: op.help.key, ReadOnly: op.readOnly, Schema: op.schema, Route: "memo_ingress"})
	}

	for _, op := range issueOperations {
		ops = append(ops, operationContract{Key: op.help.key, ReadOnly: op.readOnly, Schema: op.schema, Route: "issue_ingress"})
	}
	ops = append(ops, sessionContracts()...)
	ops = append(ops, feedbackContract())
	ops = append(ops, primitiveContracts()...)
	return ops
})

func registeredContracts() []operationContract {
	return append([]operationContract(nil), registeredContractList()...)
}

var registeredContractIndex = sync.OnceValue(func() map[string]operationContract {
	out := map[string]operationContract{}
	for _, op := range registeredContractList() {
		if _, ok := out[op.Key]; ok {
			panic("duplicate canonical operation " + op.Key)
		}
		out[op.Key] = op
	}
	for _, op := range registeredContractList() {
		for _, alias := range op.Aliases {
			// Only fully-qualified discovery keys participate here. Wire aliases
			// and empty defaults remain with their owning domain.
			if !strings.Contains(alias, ".") {
				continue
			}
			if _, ok := out[alias]; ok {
				panic("duplicate operation alias " + alias)
			}
			out[alias] = op
		}
	}
	return out
})

func registeredContractByHelp(key string) (operationContract, bool) {
	op, ok := registeredContractIndex()[key]
	return op, ok
}
