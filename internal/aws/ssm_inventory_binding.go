package aws

import (
	"context"
	"net/http"
)

// The browser receives an opaque, scope-only cookie. It acquires no native SDK
// signing credential, command authority, terminal session or general AWS context.
type inventoryBrowserKey struct{}
type inventoryBrowserScope struct {
	caller ssmSessionCaller
	node   inventoryNode
}

func inventorySignedCaller(r *http.Request) (ssmSessionCaller, error) {
	if _, ok := r.Context().Value(terminalBoundaryKey{}).(terminalBoundary); ok {
		return ssmSessionCaller{}, inventoryAccessDenied
	}
	if _, ok := r.Context().Value(consoleInstanceBoundaryKey{}).(consoleInstanceBoundary); ok {
		return ssmSessionCaller{}, inventoryAccessDenied
	}
	if _, ok := r.Context().Value(inventoryBrowserKey{}).(inventoryBrowserScope); ok {
		return ssmSessionCaller{}, inventoryAccessDenied
	}
	caller, err := bindSSMSessionCaller(r)
	if err != nil {
		return caller, inventoryAccessDenied
	}
	return caller, nil
}

var inventoryAccessDenied = ssmFailure{"AccessDeniedException", "A current local role session authorized for this inventory request is required."}

type inventoryNode struct {
	lease EC2GuestLease
	plan  string
}

// Only the retained managed runtime can attest to a plan and lease together.
type inventoryNodeResolver interface {
	resolveInventoryNode(context.Context, string, string) (inventoryNode, error)
}

func (a *SSMCommandAPI) inventoryNode(ctx context.Context, region, instance string) (inventoryNode, error) {
	resolver, ok := a.backend.(inventoryNodeResolver)
	if !ok {
		return inventoryNode{}, invalidInventoryNode
	}
	node, err := resolver.resolveInventoryNode(ctx, region, instance)
	lease := node.lease
	if err != nil || node.plan == "" || !validGuestRecord(lease) || lease.State != "held" || lease.Owner.Region != region || lease.Owner.Instance != instance {
		return inventoryNode{}, invalidInventoryNode
	}
	return node, nil
}

func (a *SSMCommandAPI) currentInventoryNode(ctx context.Context, region, instance string) (inventoryNode, error) {
	node, err := a.inventoryNode(ctx, region, instance)
	if err != nil {
		return inventoryNode{}, err
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return inventoryNode{}, err
	}
	defer tx.Rollback()
	if err := inventoryTarget(ctx, tx, node); err != nil {
		return inventoryNode{}, err
	}
	return node, tx.Commit()
}

// InventoryConsoleBinding can be issued only by a genuine signed role already
// allowed to list inventory. Both the original session and exact held node are
// revalidated before a code is redeemed and on every subsequent request.
func (a *SSMCommandAPI) InventoryConsoleBinding(r *http.Request, authority *STSAuthority, region, instance string) (func(*http.Request) (*http.Request, SDKIdentity, error), error) {
	caller, err := inventorySignedCaller(r)
	if err != nil || a == nil || caller.authority != authority || !validSSMDocumentRegion(region) || !nativeCommandInstance.MatchString(instance) {
		return nil, inventoryAccessDenied
	}
	if err = caller.authorize(r.Context(), "ssm:ListInventoryEntries", "*", ""); err != nil {
		return nil, err
	}
	node, err := a.currentInventoryNode(r.Context(), region, instance)
	if err != nil {
		return nil, err
	}
	scope := inventoryBrowserScope{caller: caller, node: node}
	return func(next *http.Request) (*http.Request, SDKIdentity, error) {
		if err := caller.authorize(next.Context(), "ssm:ListInventoryEntries", "*", ""); err != nil {
			return nil, SDKIdentity{}, err
		}
		now, err := a.currentInventoryNode(next.Context(), region, instance)
		if err != nil || now != node {
			return nil, SDKIdentity{}, invalidInventoryNode
		}
		ctx := context.WithValue(next.Context(), inventoryBrowserKey{}, scope)
		return next.Clone(ctx), caller.identity, nil
	}, nil
}

func inventoryCaller(r *http.Request) (ssmSessionCaller, string, *inventoryNode, error) {
	if scoped, ok := r.Context().Value(inventoryBrowserKey{}).(inventoryBrowserScope); ok {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Amz-Security-Token") != "" {
			return ssmSessionCaller{}, "", nil, inventoryAccessDenied
		}
		return scoped.caller, scoped.node.lease.Owner.Region, &scoped.node, nil
	}
	caller, err := inventorySignedCaller(r)
	if err != nil {
		return caller, "", nil, err
	}
	sig, err := parseSDKSignature(r)
	if err != nil || sig.service != "ssm" {
		return ssmSessionCaller{}, "", nil, inventoryAccessDenied
	}
	return caller, sig.region, nil, nil
}
