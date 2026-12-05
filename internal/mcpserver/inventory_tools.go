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

	"github.com/fan/controlhub/internal/model"
)

const (
	maxResourceSearchLength = 128
	maxResourcePageSize     = 50
	defaultResourcePageSize = 20
	maxTopologyDepth        = 32
)

type listResourcesInput struct {
	Search        string `json:"search,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	ResourceType  string `json:"resourceType,omitempty"`
	Page          int    `json:"page,omitempty"`
	PageSize      int    `json:"pageSize,omitempty"`
}

type resourceListOutput struct {
	Items    []model.Resource `json:"items"`
	PageInfo *model.PageInfo  `json:"pageInfo"`
}

func (c *client) listResources(ctx context.Context, in listResourcesInput) (any, error) {
	page := in.Page
	if page == 0 {
		page = 1
	}
	if page < 1 || page > model.MaxPage {
		return nil, errors.New("invalid page")
	}
	pageSize := in.PageSize
	if pageSize == 0 {
		pageSize = defaultResourcePageSize
	}
	if pageSize < 1 || pageSize > maxResourcePageSize {
		return nil, errors.New("pageSize must be between 1 and 50")
	}

	search := strings.TrimSpace(in.Search)
	if search != "" {
		if len(search) > maxResourceSearchLength || utf8.RuneCountInString(search) > maxResourceSearchLength || !utf8.ValidString(search) || strings.IndexByte(search, 0) >= 0 || c.containsToken(search) {
			return nil, errors.New("invalid resource search")
		}
	}

	resourceType := strings.TrimSpace(in.ResourceType)
	if resourceType != "" {
		if c.containsToken(resourceType) || model.ResourceType(resourceType).Validate() != nil {
			return nil, errors.New("invalid resourceType")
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
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          "/resources?" + q.Encode(),
		out:           &out,
		strict:        true,
		requiredScope: model.MachineScopeInventoryRead,
	}); err != nil {
		return nil, err
	}
	if out.Items == nil || out.PageInfo == nil || len(out.Items) > pageSize || out.PageInfo.Page != page || out.PageInfo.PageSize != pageSize {
		return nil, errors.New("unexpected resource list response")
	}
	for i := range out.Items {
		normalizeResourceForOutput(&out.Items[i])
	}
	return out, nil
}

type resourceProfileInput struct {
	ResourceID uint64 `json:"resourceId"`
}

type resourceProfileOutput struct {
	Resource   model.Resource `json:"resource"`
	Profile    map[string]any `json:"profile"`
	ReviewPath string         `json:"reviewPath"`
}

func (c *client) getResourceProfile(ctx context.Context, in resourceProfileInput) (any, error) {
	if in.ResourceID == 0 {
		return nil, errors.New("resourceId must be a positive integer")
	}

	var resourceWrap struct {
		Resource *model.Resource `json:"resource"`
	}
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          fmt.Sprintf("/resources/%d", in.ResourceID),
		out:           &resourceWrap,
		strict:        true,
		requiredScope: model.MachineScopeInventoryRead,
	}); err != nil {
		return nil, err
	}
	if resourceWrap.Resource == nil || resourceWrap.Resource.ID != in.ResourceID {
		return nil, errors.New("unexpected resource detail response")
	}

	var profileResp model.ResourceProfileResponse
	profile := map[string]any{}
	err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          fmt.Sprintf("/resources/%d/profile", in.ResourceID),
		out:           &profileResp,
		strict:        true,
		requiredScope: model.MachineScopeInventoryRead,
		allowNotFound: true,
	})
	if err != nil {
		if !errors.Is(err, errUpstreamNotFound) {
			return nil, err
		}
	} else {
		if profileResp.ResourceID != in.ResourceID {
			return nil, errors.New("unexpected resource profile response")
		}
		if profileResp.Profile != nil {
			profile = profileResp.Profile
		}
	}

	res := *resourceWrap.Resource
	normalizeResourceForOutput(&res)
	return resourceProfileOutput{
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
	ResourceID    uint64 `json:"resourceId,omitempty"`
	EnvironmentID uint64 `json:"environmentId,omitempty"`
	Depth         int    `json:"depth,omitempty"`
	Direction     string `json:"direction,omitempty"`
	RelationType  string `json:"relationType,omitempty"`
}

type topologyOutput struct {
	model.TopologyResponse
	ReviewPath string `json:"reviewPath"`
}

func (c *client) traverseTopology(ctx context.Context, in traverseTopologyInput) (any, error) {
	if (in.ResourceID == 0) == (in.EnvironmentID == 0) {
		return nil, errors.New("specify exactly one of resourceId or environmentId")
	}
	if in.Depth < 0 || in.Depth > maxTopologyDepth {
		return nil, errors.New("depth must be between 1 and 32")
	}

	direction := strings.TrimSpace(in.Direction)
	relationType := strings.TrimSpace(in.RelationType)
	if c.containsToken(direction, relationType) {
		return nil, errors.New("invalid topology request")
	}
	if in.EnvironmentID != 0 && (direction != "" || relationType != "") {
		return nil, errors.New("direction and relationType are only supported with resourceId")
	}
	if direction != "" {
		switch model.TopologyDirection(direction) {
		case model.TopologyDirectionBoth, model.TopologyDirectionUpstream, model.TopologyDirectionDownstream:
		default:
			return nil, errors.New("direction must be both, upstream, or downstream")
		}
	}
	if relationType != "" {
		if model.RelationType(relationType).Validate() != nil {
			return nil, errors.New("invalid relationType")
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
	if err := c.doRequest(ctx, requestOptions{
		method:        http.MethodGet,
		path:          path,
		out:           &resp,
		strict:        true,
		requiredScope: model.MachineScopeRelationsRead,
	}); err != nil {
		return nil, err
	}
	if resp.Nodes == nil || resp.Edges == nil || (in.ResourceID != 0 && resp.RootResourceID != in.ResourceID) {
		return nil, errors.New("unexpected topology response")
	}
	if resp.Groups == nil {
		resp.Groups = []model.TopologyGroup{}
	}
	return topologyOutput{
		TopologyResponse: resp,
		ReviewPath:       reviewPath,
	}, nil
}
