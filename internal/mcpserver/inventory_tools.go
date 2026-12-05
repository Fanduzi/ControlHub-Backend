package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxResourceSearchLength = 128
	maxResourcePageSize     = 50
	defaultResourcePageSize = 20
	maxTopologyDepth        = 32
)

type listResourcesInput struct {
	Search        string `json:"search,omitempty" jsonschema:"Optional free-text filter over resource name, displayName, aliases, externalId, FQDN, IP, hostname, or endpoint (max 128 chars)"`
	EnvironmentID uint64 `json:"environmentId,omitempty" jsonschema:"Optional environment ID filter"`
	ResourceType  string `json:"resourceType,omitempty" jsonschema:"Optional resource type filter: host, database_instance, database_cluster, service, domain_name, virtual_ip, database_proxy, or control_plane_component"`
	Page          int    `json:"page,omitempty" jsonschema:"One-based page number; defaults to 1"`
	PageSize      int    `json:"pageSize,omitempty" jsonschema:"Items per page (1-50); defaults to 20"`
}

type resourceListOutput struct {
	Items    []model.Resource `json:"items"`
	PageInfo *model.PageInfo  `json:"pageInfo"`
}

func (u *Upstream) listResources(ctx context.Context, _ *mcp.CallToolRequest, in listResourcesInput) (*mcp.CallToolResult, resourceListOutput, error) {
	var empty resourceListOutput
	page := in.Page
	if page == 0 {
		page = 1
	}
	if page < 1 || page > model.MaxPage {
		return nil, empty, errors.New("invalid page")
	}
	pageSize := in.PageSize
	if pageSize == 0 {
		pageSize = defaultResourcePageSize
	}
	if pageSize < 1 || pageSize > maxResourcePageSize {
		return nil, empty, errors.New("pageSize must be between 1 and 50")
	}

	search := strings.TrimSpace(in.Search)
	if search != "" {
		if len(search) > maxResourceSearchLength || utf8.RuneCountInString(search) > maxResourceSearchLength || !utf8.ValidString(search) || strings.IndexByte(search, 0) >= 0 || u.containsToken(search) {
			return nil, empty, errors.New("invalid resource search")
		}
	}

	resourceType := strings.TrimSpace(in.ResourceType)
	if resourceType != "" {
		if u.containsToken(resourceType) || model.ResourceType(resourceType).Validate() != nil {
			return nil, empty, errors.New("invalid resourceType")
		}
	}

	q := url.Values{
		"page":     {strconv.Itoa(page)},
		"pageSize": {strconv.Itoa(pageSize)},
	}
	if search != "" {
		q.Set("q", search)
	}
	if in.EnvironmentID != 0 {
		q.Set("environmentId", strconv.FormatUint(in.EnvironmentID, 10))
	}
	if resourceType != "" {
		q.Set("resourceType", resourceType)
	}

	var out resourceListOutput
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          "/resources?" + q.Encode(),
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInventoryRead,
	}); err != nil {
		return nil, empty, err
	}
	if out.Items == nil || out.PageInfo == nil || len(out.Items) > pageSize || out.PageInfo.Page != page || out.PageInfo.PageSize != pageSize {
		return nil, empty, errors.New("unexpected resource list response")
	}
	for i := range out.Items {
		normalizeResourceForOutput(&out.Items[i])
	}
	return nil, out, nil
}

type resourceProfileInput struct {
	ResourceID uint64 `json:"resourceId" jsonschema:"Positive resource ID to inspect"`
}

type resourceProfileOutput struct {
	Resource   model.Resource `json:"resource"`
	Profile    map[string]any `json:"profile"`
	ReviewPath string         `json:"reviewPath"`
}

func (u *Upstream) getResourceProfile(ctx context.Context, _ *mcp.CallToolRequest, in resourceProfileInput) (*mcp.CallToolResult, resourceProfileOutput, error) {
	var empty resourceProfileOutput
	if in.ResourceID == 0 {
		return nil, empty, errors.New("resourceId must be a positive integer")
	}

	var resourceWrap struct {
		Resource *model.Resource `json:"resource"`
	}
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          fmt.Sprintf("/resources/%d", in.ResourceID),
		out:           &resourceWrap,
		strict:        true,
		requiredScope: model.MachineScopeInventoryRead,
	}); err != nil {
		return nil, empty, err
	}
	if resourceWrap.Resource == nil || resourceWrap.Resource.ID != in.ResourceID {
		return nil, empty, errors.New("unexpected resource detail response")
	}

	var profileResp model.ResourceProfileResponse
	profile := map[string]any{}
	err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          fmt.Sprintf("/resources/%d/profile", in.ResourceID),
		out:           &profileResp,
		strict:        true,
		requiredScope: model.MachineScopeInventoryRead,
		allowNotFound: true,
	})
	if err != nil {
		if !errors.Is(err, errUpstreamNotFound) {
			return nil, empty, err
		}
	} else {
		if profileResp.ResourceID != in.ResourceID {
			return nil, empty, errors.New("unexpected resource profile response")
		}
		if profileResp.Profile != nil {
			profile = profileResp.Profile
		}
	}

	res := *resourceWrap.Resource
	normalizeResourceForOutput(&res)
	return nil, resourceProfileOutput{
		Resource:   res,
		Profile:    profile,
		ReviewPath: fmt.Sprintf("/resources/%d", in.ResourceID),
	}, nil
}

func normalizeResourceForOutput(res *model.Resource) {
	if res.Labels == nil {
		res.Labels = map[string]string{}
	}
	if res.Aliases == nil {
		res.Aliases = []string{}
	}
	if res.ExternalIdentifiers == nil {
		res.ExternalIdentifiers = []model.ResourceExternalIdentifier{}
	}
}

type traverseTopologyInput struct {
	ResourceID    uint64 `json:"resourceId,omitempty" jsonschema:"Root resource ID to traverse from (provide exactly one of resourceId or environmentId)"`
	EnvironmentID uint64 `json:"environmentId,omitempty" jsonschema:"Environment ID to inspect topology workspace (provide exactly one of resourceId or environmentId)"`
	Depth         int    `json:"depth,omitempty" jsonschema:"Traversal depth (1-32); defaults to server default (2)"`
	Direction     string `json:"direction,omitempty" jsonschema:"Traversal direction (resourceId only): both, upstream, or downstream"`
	RelationType  string `json:"relationType,omitempty" jsonschema:"Optional relation type filter (resourceId only): depends_on, member_of, runs_on, points_to, fronts, manages, or replicates_to"`
}

type topologyOutput struct {
	model.TopologyResponse
	ReviewPath string `json:"reviewPath"`
}

func (u *Upstream) traverseTopology(ctx context.Context, _ *mcp.CallToolRequest, in traverseTopologyInput) (*mcp.CallToolResult, topologyOutput, error) {
	var empty topologyOutput
	if (in.ResourceID == 0) == (in.EnvironmentID == 0) {
		return nil, empty, errors.New("specify exactly one of resourceId or environmentId")
	}
	if in.Depth < 0 || in.Depth > maxTopologyDepth {
		return nil, empty, errors.New("depth must be between 1 and 32")
	}

	direction := strings.TrimSpace(in.Direction)
	relationType := strings.TrimSpace(in.RelationType)
	if u.containsToken(direction, relationType) {
		return nil, empty, errors.New("invalid topology request")
	}
	if in.EnvironmentID != 0 && (direction != "" || relationType != "") {
		return nil, empty, errors.New("direction and relationType are only supported with resourceId")
	}
	if direction != "" {
		switch model.TopologyDirection(direction) {
		case model.TopologyDirectionBoth, model.TopologyDirectionUpstream, model.TopologyDirectionDownstream:
		default:
			return nil, empty, errors.New("direction must be both, upstream, or downstream")
		}
	}
	if relationType != "" {
		if model.RelationType(relationType).Validate() != nil {
			return nil, empty, errors.New("invalid relationType")
		}
	}

	q := make(url.Values)
	if in.Depth > 0 {
		q.Set("depth", strconv.Itoa(in.Depth))
	}
	if direction != "" {
		q.Set("direction", direction)
	}
	if relationType != "" {
		q.Set("relationType", relationType)
	}

	var path, reviewPath string
	if in.ResourceID != 0 {
		path = fmt.Sprintf("/resources/%d/topology", in.ResourceID)
		reviewPath = fmt.Sprintf("/topology?resourceId=%d", in.ResourceID)
	} else {
		path = fmt.Sprintf("/environments/%d/topology", in.EnvironmentID)
		reviewPath = fmt.Sprintf("/topology?environmentId=%d", in.EnvironmentID)
	}
	if len(q) != 0 {
		path += "?" + q.Encode()
	}

	var resp model.TopologyResponse
	if err := u.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &resp,
		strict:        true,
		requiredScope: model.MachineScopeRelationsRead,
	}); err != nil {
		return nil, empty, err
	}
	if resp.Nodes == nil || resp.Edges == nil || (in.ResourceID != 0 && resp.RootResourceID != in.ResourceID) {
		return nil, empty, errors.New("unexpected topology response")
	}
	if resp.Groups == nil {
		resp.Groups = []model.TopologyGroup{}
	}
	return nil, topologyOutput{
		TopologyResponse: resp,
		ReviewPath:       reviewPath,
	}, nil
}
