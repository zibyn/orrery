package api

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/objectstore"
	"github.com/zibyn/orrery/internal/store"
)

// maxPresignObjects bounds one Presign (defaults.md, node-protocol.md).
const maxPresignObjects = 1000

// Presign issues object store URLs to an authenticated Node
// (docs/spec/node-protocol.md "Presign"). It signs nothing the Node is not
// entitled to, and answers InvalidArgument for the whole batch otherwise
// (node-protocol.md: never NotFound, which would make the Agent clear its
// identity).
func (n *nodeService) Presign(ctx context.Context, req *nodev1.PresignRequest) (*nodev1.PresignResponse, error) {
	// Bounded so the reply stays under gRPC's default 4 MiB (defaults.md).
	if len(req.GetSha256())+len(req.GetManifests())+len(req.GetGenerations()) > maxPresignObjects {
		return nil, status.Errorf(codes.InvalidArgument, "at most %d objects per Presign", maxPresignObjects)
	}
	node, err := n.s.authenticateNode(ctx)
	if err != nil {
		return nil, err
	}
	method := req.GetMethod()
	if method != "GET" && method != "PUT" {
		return nil, status.Error(codes.InvalidArgument, `method must be "GET" or "PUT"`)
	}
	if len(req.GetManifests()) > 0 {
		// Volumes read their content through Generations, not manifests.
		return nil, status.Error(codes.InvalidArgument, "manifests are not supported")
	}
	if lists := nonEmpty(req.GetSha256()) + nonEmpty(req.GetGenerations()); lists != 1 {
		return nil, status.Error(codes.InvalidArgument, "exactly one of sha256 or generations is required")
	}
	if n.s.objects == nil {
		return nil, status.Error(codes.Unavailable, "object storage is not configured")
	}

	// Authorize the whole batch before signing anything. The owner comes from
	// the reference row: CAS keys are owner-scoped.
	owners := make([]uuid.UUID, 0, len(req.GetSha256()))
	for _, digest := range req.GetSha256() {
		var owner uuid.UUID
		var ok bool
		if method == "PUT" {
			owner, ok, err = n.s.authorizePublishObject(ctx, node, digest)
		} else {
			owner, ok, err = n.s.authorizeSandboxObject(ctx, node, digest)
		}
		if err != nil {
			n.s.log.Error("authorize presign object", "node_id", node.ID, "error", err)
			return nil, status.Error(codes.Internal, "authorize object")
		}
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "object is not authorized for this Node")
		}
		owners = append(owners, owner)
	}

	generationOwners := make([]uuid.UUID, 0, len(req.GetGenerations()))
	for _, id := range req.GetGenerations() {
		owner, ok, err := n.s.authorizeGeneration(ctx, node, id, method)
		if err != nil {
			n.s.log.Error("authorize presign Generation", "node_id", node.ID, "error", err)
			return nil, status.Error(codes.Internal, "authorize Generation")
		}
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "Generation is not authorized for this Node")
		}
		generationOwners = append(generationOwners, owner)
	}

	resp := &nodev1.PresignResponse{Urls: make([]string, 0, len(req.GetSha256())+len(req.GetGenerations()))}
	for i, digest := range req.GetSha256() {
		var url string
		if method == "PUT" {
			url, err = n.s.objects.PresignPutURL(ctx, owners[i].String(), digest)
		} else {
			url, err = n.s.objects.PresignGetURL(ctx, owners[i].String(), digest)
		}
		if err != nil {
			n.s.log.Error("presign object", "node_id", node.ID, "error", err)
			return nil, status.Error(codes.Internal, "presign object")
		}
		resp.Urls = append(resp.Urls, url)
	}
	for i, id := range req.GetGenerations() {
		var url string
		if method == "PUT" {
			url, err = n.s.objects.PresignGenerationPutURL(ctx, generationOwners[i].String(), id)
		} else {
			url, err = n.s.objects.PresignGenerationGetURL(ctx, generationOwners[i].String(), id)
		}
		if err != nil {
			n.s.log.Error("presign Generation", "node_id", node.ID, "error", err)
			return nil, status.Error(codes.Internal, "presign Generation")
		}
		resp.Urls = append(resp.Urls, url)
	}
	return resp, nil
}

func nonEmpty(list []string) int {
	if len(list) == 0 {
		return 0
	}
	return 1
}

// authorizeGeneration reports whether a Generation manifest may be signed:
// GET for the head of a Sandbox on this Node, PUT for an open upload of one
// (node-protocol.md "Presign").
func (s *Server) authorizeGeneration(ctx context.Context, node store.Node, rawID, method string) (uuid.UUID, bool, error) {
	id, err := uuid.Parse(rawID)
	if err != nil {
		return uuid.Nil, false, nil
	}
	var owner uuid.UUID
	if method == "PUT" {
		owner, err = s.q.FindGenerationUploadOwner(ctx, store.FindGenerationUploadOwnerParams{NodeID: node.ID, ID: id})
	} else {
		owner, err = s.q.FindNodeHeadGenerationOwner(ctx, store.FindNodeHeadGenerationOwnerParams{NodeID: &node.ID, HeadGenerationID: &id})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return owner, true, nil
}

// authorizeSandboxObject reports whether sha256 is stored in a Generation
// that a Sandbox allocated to this Node has as its head or mounts read-only.
// It returns the owner whose CAS key the URL addresses (the CAS model: keys
// are owner-scoped, and a Node is not a User).
func (s *Server) authorizeSandboxObject(ctx context.Context, node store.Node, sha256 string) (uuid.UUID, bool, error) {
	owner, err := s.q.FindNodeHeadGenerationObjectOwner(ctx, store.FindNodeHeadGenerationObjectOwnerParams{
		NodeID: &node.ID, Sha256: sha256,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	return owner, err == nil, err
}

// authorizePublishObject reports whether sha256 is one of the objects of an
// open Generation upload assigned to this Node (node-protocol.md "Generation
// 提交") and is still missing from the store (node-protocol.md "Presign"). It
// returns the owner whose CAS key the URL addresses (the CAS model: keys are
// owner-scoped).
func (s *Server) authorizePublishObject(ctx context.Context, node store.Node, sha256 string) (uuid.UUID, bool, error) {
	if s.objects == nil {
		return uuid.Nil, false, nil
	}
	owner, err := s.q.FindGenerationUploadObjectOwner(ctx, store.FindGenerationUploadObjectOwnerParams{
		NodeID: node.ID, Sha256: sha256,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	// The Agent receives the missing set from SubmitGeneration, but verify it:
	// an object that is already stored and correct needs no PUT.
	stored, err := s.objects.HeadSHA256(ctx, owner.String(), sha256)
	if err == nil && stored == sha256 {
		return uuid.Nil, false, nil
	}
	if err != nil && !errors.Is(err, objectstore.ErrNotFound) {
		return uuid.Nil, false, err
	}
	return owner, true, nil
}
