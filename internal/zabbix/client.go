package zabbix

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type AuthMethod string

const (
	AuthToken        AuthMethod = "token"
	AuthUserPassword AuthMethod = "userpass"
)

var ErrNotFound = errors.New("zabbix object not found")

func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// deleteResult turns the error Zabbix returns when deleting an object that no longer exists into
// ErrNotFound, so that destroying a resource deleted outside Terraform succeeds. Zabbix uses the
// same message when the object exists but the user may not see it.
func deleteResult(err error) error {
	var apiErr *apiError
	if errors.As(err, &apiErr) && strings.Contains(apiErr.Data, "No permissions to referred object or it does not exist") {
		return fmt.Errorf("%w: %s", ErrNotFound, apiErr.Data)
	}
	return err
}

// FlexInt unmarshals from JSON string or number (Zabbix API may return either).
type FlexInt int

// FlexIntFrom converts an int to FlexInt.
func FlexIntFrom(v int) FlexInt { return FlexInt(v) }

func (v *FlexInt) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return err
		}
		*v = FlexInt(n)
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	*v = FlexInt(n)
	return nil
}

type Auth struct {
	Method   AuthMethod
	Token    string
	Username string
	Password string
}

type ClientConfig struct {
	URL             string
	Timeout         time.Duration
	InsecureSkipTLS bool
	Auth            Auth
}

type Client struct {
	url        string
	httpClient *http.Client
	auth       Auth

	mu          sync.Mutex
	sessionAuth string
	rpcID       int64
	version     *APIVersion
}

// APIVersion is the Zabbix API version reported by apiinfo.version (e.g. "7.4.2").
type APIVersion struct {
	Major int
	Minor int
}

// AtLeast reports whether the version is >= major.minor.
func (v APIVersion) AtLeast(major, minor int) bool {
	if v.Major != major {
		return v.Major > major
	}
	return v.Minor >= minor
}

func parseAPIVersion(raw string) (APIVersion, error) {
	parts := strings.SplitN(strings.TrimSpace(raw), ".", 3)
	if len(parts) < 2 {
		return APIVersion{}, fmt.Errorf("unexpected Zabbix API version %q", raw)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return APIVersion{}, fmt.Errorf("unexpected Zabbix API version %q", raw)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return APIVersion{}, fmt.Errorf("unexpected Zabbix API version %q", raw)
	}
	return APIVersion{Major: major, Minor: minor}, nil
}

// Version returns the Zabbix API version, querying apiinfo.version once and caching the result.
func (c *Client) Version(ctx context.Context) (APIVersion, error) {
	c.mu.Lock()
	if c.version != nil {
		v := *c.version
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()

	var raw string
	if err := c.callNoAuth(ctx, "apiinfo.version", map[string]any{}, &raw); err != nil {
		return APIVersion{}, err
	}
	v, err := parseAPIVersion(raw)
	if err != nil {
		return APIVersion{}, err
	}

	c.mu.Lock()
	c.version = &v
	c.mu.Unlock()
	return v, nil
}

// usesAuthHeader: "Authorization: Bearer" is supported since 6.4, and the "auth" request field
// was removed in 7.2.
func (c *Client) usesAuthHeader(ctx context.Context) (bool, error) {
	v, err := c.Version(ctx)
	if err != nil {
		return false, err
	}
	return v.AtLeast(6, 4), nil
}

// hasSeparateGroupTypes: since 6.2 host groups and template groups are distinct objects
// (selectHostGroups/selectTemplateGroups, usergroup hostgroup_rights). The old selectGroups and
// usergroup rights parameters were removed in 7.2.
func (c *Client) hasSeparateGroupTypes(ctx context.Context) (bool, error) {
	v, err := c.Version(ctx)
	if err != nil {
		return false, err
	}
	return v.AtLeast(6, 2), nil
}

type rpcRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
	Auth    string      `json:"auth,omitempty"`
	ID      int64       `json:"id"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
	ID      int64           `json:"id"`
}

func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("Zabbix URL is required")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: cfg.InsecureSkipTLS}, //nolint:gosec
	}

	return &Client{
		url: cfg.URL,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: transport,
		},
		auth:  cfg.Auth,
		rpcID: 1,
	}, nil
}

func (c *Client) nextID() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rpcID++
	return c.rpcID
}

func (c *Client) ensureAuth(ctx context.Context) (string, error) {
	if c.auth.Method == AuthToken {
		if c.auth.Token == "" {
			return "", errors.New("api_token is empty")
		}
		return c.auth.Token, nil
	}

	c.mu.Lock()
	if c.sessionAuth != "" {
		token := c.sessionAuth
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()

	v, err := c.Version(ctx)
	if err != nil {
		return "", err
	}
	// user.login: "user" was renamed to "username" in 5.4.
	userField := "username"
	if !v.AtLeast(5, 4) {
		userField = "user"
	}
	params := map[string]any{
		userField:  c.auth.Username,
		"password": c.auth.Password,
	}

	var token string
	if err := c.callNoAuth(ctx, "user.login", params, &token); err != nil {
		return "", err
	}

	c.mu.Lock()
	c.sessionAuth = token
	c.mu.Unlock()

	return token, nil
}

func (c *Client) Ping(ctx context.Context) error {
	_, err := c.Version(ctx)
	return err
}

func (c *Client) callNoAuth(ctx context.Context, method string, params interface{}, out interface{}) error {
	return c.call(ctx, method, params, false, out)
}

func (c *Client) callAuth(ctx context.Context, method string, params interface{}, out interface{}) error {
	return c.call(ctx, method, params, true, out)
}

// call sends a JSON-RPC request. With username/password authentication, an expired or
// terminated session is renewed once (new user.login) and the request is retried.
//
// A "Database error occurred" is retried a few times: Zabbix reports it when concurrent
// requests (OpenTofu applies up to 10 changes in parallel) collide while allocating object IDs.
// The failed transaction is rolled back, so the request can be sent again safely.
func (c *Client) call(ctx context.Context, method string, params interface{}, withAuth bool, out interface{}) error {
	var err error
	for attempt := 0; ; attempt++ {
		err = c.doCall(ctx, method, params, withAuth, out)
		if err != nil && withAuth && c.auth.Method == AuthUserPassword && isSessionError(err) {
			c.mu.Lock()
			c.sessionAuth = ""
			c.mu.Unlock()
			err = c.doCall(ctx, method, params, withAuth, out)
		}
		if err == nil || !isTransientDBError(err) || attempt >= len(dbRetryDelays) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(dbRetryDelays[attempt]):
		}
	}
}

// dbRetryDelays are the waits before each new attempt after a transient database error.
var dbRetryDelays = []time.Duration{200 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second}

// isTransientDBError reports whether the API failed on a database error (e.g. a duplicate key
// on the ids table or a deadlock between concurrent requests).
func isTransientDBError(err error) bool {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return false
	}
	return strings.Contains(strings.ToLower(apiErr.Data), "database error")
}

// apiError is an error returned by the Zabbix API.
type apiError struct {
	Code    int
	Message string
	Data    string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("zabbix api error (%d) %s: %s", e.Code, e.Message, e.Data)
}

// isSessionError reports whether the API rejected the session token (expired, logged out).
func isSessionError(err error) bool {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return false
	}
	text := strings.ToLower(apiErr.Message + " " + apiErr.Data)
	return strings.Contains(text, "session terminated") || strings.Contains(text, "not authorized") ||
		strings.Contains(text, "not authorised")
}

func (c *Client) doCall(ctx context.Context, method string, params interface{}, withAuth bool, out interface{}) error {
	requestBody := rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
		ID:      c.nextID(),
	}
	bearer := ""
	if withAuth {
		token, err := c.ensureAuth(ctx)
		if err != nil {
			return err
		}
		useHeader, err := c.usesAuthHeader(ctx)
		if err != nil {
			return err
		}
		if useHeader {
			bearer = token
		} else {
			requestBody.Auth = token
		}
	}

	rawReq, err := json.Marshal(requestBody)
	if err != nil {
		return err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(rawReq))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json-rpc")
	if bearer != "" {
		httpReq.Header.Set("Authorization", "Bearer "+bearer)
	}

	httpResp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer httpResp.Body.Close()

	rawResp, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return err
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode > 299 {
		return fmt.Errorf("http status %d: %s", httpResp.StatusCode, string(rawResp))
	}

	var payload rpcResponse
	if err := json.Unmarshal(rawResp, &payload); err != nil {
		return err
	}
	if payload.Error != nil {
		return &apiError{Code: payload.Error.Code, Message: payload.Error.Message, Data: payload.Error.Data}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(payload.Result, out)
}

type Tag struct {
	Tag   string `json:"tag"`
	Value string `json:"value"`
}

type SNMPDetails struct {
	// Zabbix 6.4 returns version as a JSON string ("2"), flexInt handles both string and number.
	Version   FlexInt `json:"version,omitempty"`
	Community string  `json:"community,omitempty"`
	Security  string  `json:"securityname,omitempty"`
	AuthProto string  `json:"authprotocol,omitempty"`
	AuthPass  string  `json:"authpassphrase,omitempty"`
	PrivProto string  `json:"privprotocol,omitempty"`
	PrivPass  string  `json:"privpassphrase,omitempty"`
	Context   string  `json:"contextname,omitempty"`
}

// parseInt accepts JSON number or string for Zabbix API compatibility (some versions return main/type/useip as string).
func parseInt(v interface{}) int {
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		i, _ := strconv.Atoi(x)
		return i
	case int:
		return x
	default:
		return 0
	}
}

// parseString accepts JSON string or number for Zabbix API compatibility (e.g. port, status as number).
func parseString(v interface{}) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	default:
		return ""
	}
}

type hostInterfaceJSON struct {
	InterfaceID string          `json:"interfaceid,omitempty"`
	Type        interface{}     `json:"type"`
	Main        interface{}     `json:"main"`
	UseIP       interface{}     `json:"useip"`
	IP          string          `json:"ip,omitempty"`
	DNS         string          `json:"dns,omitempty"`
	Port        interface{}     `json:"port,omitempty"` // API can return number or string
	Details     json.RawMessage `json:"details,omitempty"`
}

func (hi *HostInterface) UnmarshalJSON(data []byte) error {
	var raw hostInterfaceJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	hi.InterfaceID = raw.InterfaceID
	hi.Type = parseInt(raw.Type)
	hi.Main = parseInt(raw.Main)
	hi.UseIP = parseInt(raw.UseIP)
	hi.IP = raw.IP
	hi.DNS = raw.DNS
	hi.Port = parseString(raw.Port)
	hi.Details = parseSNMPDetails(raw.Details)
	return nil
}

// parseSNMPDetails accepts details as JSON object or array (Zabbix API can return either).
func parseSNMPDetails(data json.RawMessage) *SNMPDetails {
	if len(data) == 0 {
		return nil
	}
	var single SNMPDetails
	if err := json.Unmarshal(data, &single); err == nil {
		return &single
	}
	var arr []SNMPDetails
	if err := json.Unmarshal(data, &arr); err == nil && len(arr) > 0 {
		return &arr[0]
	}
	return nil
}

type HostInterface struct {
	InterfaceID string       `json:"interfaceid,omitempty"`
	Type        int          `json:"type"`
	Main        int          `json:"main"`
	UseIP       int          `json:"useip"`
	IP          string       `json:"ip,omitempty"`
	DNS         string       `json:"dns"` // API requires dns present (use "" when using IP)
	Port        string       `json:"port,omitempty"`
	Details     *SNMPDetails `json:"details,omitempty"`
}

type Host struct {
	HostID string `json:"hostid"`
	Host   string `json:"host"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// Description is the host's free-text description.
	Description string `json:"description"`

	Interfaces []HostInterface `json:"interfaces"`
	Groups     []struct {
		GroupID string `json:"groupid"`
		Name    string `json:"name"`
	} `json:"groups"`
	ParentTemplates []struct {
		TemplateID string `json:"templateid"`
		Host       string `json:"host"`
		Name       string `json:"name"`
	} `json:"parentTemplates"`
	Tags []Tag `json:"tags"`
}

type hostJSON struct {
	HostID   interface{} `json:"hostid"`   // API can return string or number
	Host     string      `json:"host"`
	Name     string      `json:"name"`
	Status   interface{} `json:"status"`  // API can return "0"/"1" or 0/1
	Description string   `json:"description"`
	Interfaces []HostInterface `json:"interfaces"`
	Groups   []struct {
		GroupID string `json:"groupid"`
		Name    string `json:"name"`
	} `json:"groups"`
	// Zabbix 6.2+ (selectHostGroups).
	HostGroups []struct {
		GroupID string `json:"groupid"`
		Name    string `json:"name"`
	} `json:"hostgroups"`
	ParentTemplates []struct {
		TemplateID string `json:"templateid"`
		Host       string `json:"host"`
		Name       string `json:"name"`
	} `json:"parentTemplates"`
	Tags []Tag `json:"tags"`
}

func (h *Host) UnmarshalJSON(data []byte) error {
	var raw hostJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	h.HostID = parseString(raw.HostID)
	h.Host = raw.Host
	h.Name = raw.Name
	h.Status = parseString(raw.Status)
	h.Description = raw.Description
	h.Interfaces = raw.Interfaces
	h.Groups = raw.Groups
	if len(raw.HostGroups) > 0 {
		h.Groups = raw.HostGroups
	}
	h.ParentTemplates = raw.ParentTemplates
	h.Tags = raw.Tags
	return nil
}

type HostCreateRequest struct {
	Host        string
	Name        string
	Status      int
	// Description is sent only when non-nil, so an unset value leaves the host's description untouched.
	Description *string
	Interfaces  []HostInterface
	GroupIDs    []string
	TemplateIDs []string
	Tags        []Tag
}

type HostUpdateRequest = HostCreateRequest

// interfacesForHostCreate builds the interfaces payload for host.create so it matches Zabbix API expectations:
// no interfaceid, dns always set, SNMP details with version/community/bulk.
func interfacesForHostCreate(ifaces []HostInterface) []map[string]any {
	out := make([]map[string]any, 0, len(ifaces))
	for _, i := range ifaces {
		m := map[string]any{
			"type":  i.Type,
			"main":  i.Main,
			"useip": i.UseIP,
			"ip":    i.IP,
			"dns":   i.DNS,
			"port":  i.Port,
		}
		if i.Type == 2 && i.Details != nil {
			m["details"] = map[string]any{
				"version":   int(i.Details.Version),
				"community": i.Details.Community,
				"bulk":      1,
			}
		}
		out = append(out, m)
	}
	return out
}

// interfacesForHostUpdate builds the interfaces payload for host.update: same as create, with the
// interfaceid of the existing interface each one corresponds to, so that Zabbix updates it in
// place (items linked to it stay linked) instead of deleting and recreating it. An interface is
// matched, in this order, to an existing one of the same type with the same address and port,
// then the same main flag, then any one of the same type. No existing ID is used twice.
func interfacesForHostUpdate(ifaces []HostInterface, current []HostInterface) []map[string]any {
	used := make([]bool, len(current))
	ids := make([]string, len(ifaces))
	matchers := []func(want, have HostInterface) bool{
		func(want, have HostInterface) bool {
			return want.IP == have.IP && want.DNS == have.DNS && want.Port == have.Port
		},
		func(want, have HostInterface) bool { return want.Main == have.Main },
		func(want, have HostInterface) bool { return true },
	}
	for _, match := range matchers {
		for i, want := range ifaces {
			if ids[i] != "" {
				continue
			}
			for j, have := range current {
				if !used[j] && have.Type == want.Type && match(want, have) {
					ids[i] = have.InterfaceID
					used[j] = true
					break
				}
			}
		}
	}

	out := make([]map[string]any, 0, len(ifaces))
	for i, iface := range ifaces {
		m := map[string]any{
			"type":  iface.Type,
			"main":  iface.Main,
			"useip": iface.UseIP,
			"ip":    iface.IP,
			"dns":   iface.DNS,
			"port":  iface.Port,
		}
		if ids[i] != "" {
			m["interfaceid"] = ids[i]
		}
		if iface.Type == 2 && iface.Details != nil {
			m["details"] = map[string]any{
				"version":   int(iface.Details.Version),
				"community": iface.Details.Community,
				"bulk":      1,
			}
		}
		out = append(out, m)
	}
	return out
}

// HostCreate creates a host with its interfaces, groups, templates and tags in one host.create
// call. This also works for hosts with only SNMP interfaces on every supported Zabbix version
// (Zabbix 8.0 no longer has hostinterface.create/delete, so interfaces cannot be added later).
func (c *Client) HostCreate(ctx context.Context, req HostCreateRequest) (string, error) {
	groups := make([]map[string]string, 0, len(req.GroupIDs))
	for _, g := range req.GroupIDs {
		groups = append(groups, map[string]string{"groupid": g})
	}

	templates := make([]map[string]string, 0, len(req.TemplateIDs))
	for _, t := range req.TemplateIDs {
		templates = append(templates, map[string]string{"templateid": t})
	}

	params := map[string]any{
		"host":       req.Host,
		"name":       req.Name,
		"status":     req.Status,
		"interfaces": interfacesForHostCreate(req.Interfaces),
		"groups":     groups,
	}
	if len(req.Tags) > 0 {
		params["tags"] = req.Tags
	}
	if req.Description != nil {
		params["description"] = *req.Description
	}
	if len(templates) > 0 {
		params["templates"] = templates
	}

	var result struct {
		HostIDs []string `json:"hostids"`
	}
	if err := c.callAuth(ctx, "host.create", params, &result); err != nil {
		return "", err
	}
	if len(result.HostIDs) == 0 {
		return "", errors.New("host.create returned no hostid")
	}
	return result.HostIDs[0], nil
}

func (c *Client) HostGetByID(ctx context.Context, hostID string) (*Host, error) {
	separateGroups, err := c.hasSeparateGroupTypes(ctx)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"hostids":               []string{hostID},
		"output":                []string{"hostid", "host", "name", "status", "description"},
		"selectInterfaces":      "extend",
		"selectParentTemplates": []string{"templateid", "host", "name"},
		"selectTags":            "extend",
	}
	if separateGroups {
		params["selectHostGroups"] = []string{"groupid", "name"}
	} else {
		params["selectGroups"] = []string{"groupid", "name"}
	}

	var hosts []Host
	if err := c.callAuth(ctx, "host.get", params, &hosts); err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, ErrNotFound
	}
	return &hosts[0], nil
}

func (c *Client) HostUpdate(ctx context.Context, hostID string, req HostUpdateRequest) error {
	// Get current host first so we have interfaceids for existing interfaces (type,main).
	curHost, err := c.HostGetByID(ctx, hostID)
	if err != nil {
		return fmt.Errorf("host.get (interfaces): %w", err)
	}

	groups := make([]map[string]string, 0, len(req.GroupIDs))
	for _, g := range req.GroupIDs {
		groups = append(groups, map[string]string{"groupid": g})
	}

	templates := make([]map[string]string, 0, len(req.TemplateIDs))
	for _, t := range req.TemplateIDs {
		templates = append(templates, map[string]string{"templateid": t})
	}

	params := map[string]any{
		"hostid":     hostID,
		"host":       req.Host,
		"status":     strconv.Itoa(req.Status),
		"groups":     groups,
		"interfaces": interfacesForHostUpdate(req.Interfaces, curHost.Interfaces),
	}
	// nil leaves the host's tags unchanged; an empty list removes them all.
	if req.Tags != nil {
		params["tags"] = req.Tags
	}
	if req.Name != "" {
		params["name"] = req.Name
	}
	if req.Description != nil {
		params["description"] = *req.Description
	}
	// nil leaves the linked templates unchanged; an empty list unlinks them all.
	if req.TemplateIDs != nil {
		params["templates"] = templates
	}

	var ignored any
	if err := c.callAuth(ctx, "host.update", params, &ignored); err != nil {
		return fmt.Errorf("host.update: %w", err)
	}
	return nil
}

func (c *Client) HostDelete(ctx context.Context, hostID string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "host.delete", []string{hostID}, &ignored))
}

type HostGroup struct {
	GroupID string `json:"groupid"`
	Name    string `json:"name"`
}

func (c *Client) HostGroupCreate(ctx context.Context, name string) (string, error) {
	var result struct {
		GroupIDs []string `json:"groupids"`
	}
	if err := c.callAuth(ctx, "hostgroup.create", map[string]string{"name": name}, &result); err != nil {
		return "", err
	}
	if len(result.GroupIDs) == 0 {
		return "", errors.New("hostgroup.create returned no groupid")
	}
	return result.GroupIDs[0], nil
}

func (c *Client) HostGroupGetByID(ctx context.Context, id string) (*HostGroup, error) {
	params := map[string]any{
		"groupids": []string{id},
		"output":   []string{"groupid", "name"},
	}
	var groups []HostGroup
	if err := c.callAuth(ctx, "hostgroup.get", params, &groups); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, ErrNotFound
	}
	return &groups[0], nil
}

func (c *Client) HostGroupIDsByNames(ctx context.Context, names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	for _, name := range names {
		params := map[string]any{
			"output": []string{"groupid", "name"},
			"filter": map[string]any{
				"name": []string{name},
			},
		}
		var groups []HostGroup
		if err := c.callAuth(ctx, "hostgroup.get", params, &groups); err != nil {
			return nil, err
		}
		if len(groups) == 0 {
			return nil, fmt.Errorf("host group not found: %s", name)
		}
		if len(groups) > 1 {
			return nil, fmt.Errorf("ambiguous host group: %s", name)
		}
		out = append(out, groups[0].GroupID)
	}
	return out, nil
}

// HostGroupAddHosts adds existing hosts to a host group, leaving their other groups untouched.
func (c *Client) HostGroupAddHosts(ctx context.Context, groupID string, hostIDs []string) error {
	if len(hostIDs) == 0 {
		return nil
	}
	hosts := make([]map[string]string, 0, len(hostIDs))
	for _, id := range hostIDs {
		hosts = append(hosts, map[string]string{"hostid": id})
	}
	var ignored any
	return c.callAuth(ctx, "hostgroup.massadd", map[string]any{
		"groups": []map[string]string{{"groupid": groupID}},
		"hosts":  hosts,
	}, &ignored)
}

// HostGroupRemoveHosts removes hosts from a host group, leaving their other groups untouched.
// Zabbix refuses to remove a host from its last group.
func (c *Client) HostGroupRemoveHosts(ctx context.Context, groupID string, hostIDs []string) error {
	if len(hostIDs) == 0 {
		return nil
	}
	var ignored any
	return c.callAuth(ctx, "hostgroup.massremove", map[string]any{
		"groupids": []string{groupID},
		"hostids":  hostIDs,
	}, &ignored)
}

// HostIDsInGroup returns the IDs of the hosts in a host group.
func (c *Client) HostIDsInGroup(ctx context.Context, groupID string) ([]string, error) {
	var hosts []struct {
		HostID string `json:"hostid"`
	}
	if err := c.callAuth(ctx, "host.get", map[string]any{
		"groupids": []string{groupID},
		"output":   []string{"hostid"},
	}, &hosts); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(hosts))
	for _, h := range hosts {
		ids = append(ids, h.HostID)
	}
	return ids, nil
}

// HostGetByName returns the host with the given technical name, or else with the given visible
// name. It is ErrNotFound when no host matches, and an error when several hosts share the
// visible name.
func (c *Client) HostGetByName(ctx context.Context, name string) (*Host, error) {
	for _, field := range []string{"host", "name"} {
		var hosts []struct {
			HostID string `json:"hostid"`
		}
		if err := c.callAuth(ctx, "host.get", map[string]any{
			"output": []string{"hostid"},
			"filter": map[string]any{field: []string{name}},
		}, &hosts); err != nil {
			return nil, err
		}
		if len(hosts) > 1 {
			return nil, fmt.Errorf("several hosts named %q", name)
		}
		if len(hosts) == 1 {
			return c.HostGetByID(ctx, hosts[0].HostID)
		}
	}
	return nil, fmt.Errorf("host %q not found: %w", name, ErrNotFound)
}

// --- Template groups (Zabbix 6.2+) ---

// requireTemplateGroups returns an error on Zabbix versions without template groups (before 6.2,
// templates are put in host groups).
func (c *Client) requireTemplateGroups(ctx context.Context) error {
	separate, err := c.hasSeparateGroupTypes(ctx)
	if err != nil {
		return err
	}
	if !separate {
		v, _ := c.Version(ctx)
		return fmt.Errorf("template groups need Zabbix 6.2 or later (server is %d.%d): use host groups for templates", v.Major, v.Minor)
	}
	return nil
}

func (c *Client) TemplateGroupCreate(ctx context.Context, name string) (string, error) {
	if err := c.requireTemplateGroups(ctx); err != nil {
		return "", err
	}
	var result struct {
		GroupIDs []string `json:"groupids"`
	}
	if err := c.callAuth(ctx, "templategroup.create", map[string]string{"name": name}, &result); err != nil {
		return "", err
	}
	if len(result.GroupIDs) == 0 {
		return "", errors.New("templategroup.create returned no groupid")
	}
	return result.GroupIDs[0], nil
}

func (c *Client) templateGroupGet(ctx context.Context, filter map[string]any) ([]HostGroup, error) {
	if err := c.requireTemplateGroups(ctx); err != nil {
		return nil, err
	}
	params := map[string]any{"output": []string{"groupid", "name"}}
	for k, v := range filter {
		params[k] = v
	}
	var groups []HostGroup
	if err := c.callAuth(ctx, "templategroup.get", params, &groups); err != nil {
		return nil, err
	}
	return groups, nil
}

func (c *Client) TemplateGroupGetByID(ctx context.Context, id string) (*HostGroup, error) {
	groups, err := c.templateGroupGet(ctx, map[string]any{"groupids": []string{id}})
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, ErrNotFound
	}
	return &groups[0], nil
}

func (c *Client) TemplateGroupGetByName(ctx context.Context, name string) (*HostGroup, error) {
	groups, err := c.templateGroupGet(ctx, map[string]any{"filter": map[string]any{"name": []string{name}}})
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("template group %q not found: %w", name, ErrNotFound)
	}
	return &groups[0], nil
}

func (c *Client) TemplateGroupUpdate(ctx context.Context, id, name string) error {
	var ignored any
	return c.callAuth(ctx, "templategroup.update", map[string]string{"groupid": id, "name": name}, &ignored)
}

func (c *Client) TemplateGroupDelete(ctx context.Context, id string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "templategroup.delete", []string{id}, &ignored))
}

func (c *Client) HostGroupUpdate(ctx context.Context, id, name string) error {
	var ignored any
	return c.callAuth(ctx, "hostgroup.update", map[string]string{"groupid": id, "name": name}, &ignored)
}

func (c *Client) HostGroupDelete(ctx context.Context, id string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "hostgroup.delete", []string{id}, &ignored))
}

type Template struct {
	TemplateID string `json:"templateid"`
	Host       string `json:"host"`
	Name       string `json:"name"`
	Groups     []struct {
		GroupID string `json:"groupid"`
	} `json:"groups"`
	// Zabbix 6.2+ (selectTemplateGroups).
	TemplateGroups []struct {
		GroupID string `json:"groupid"`
	} `json:"templategroups"`
	Macros []struct {
		Macro string `json:"macro"`
		Value string `json:"value"`
	} `json:"macros"`
}

func (c *Client) TemplateCreate(ctx context.Context, host, name string, groupIDs []string, macros map[string]string) (string, error) {
	groups := make([]map[string]string, 0, len(groupIDs))
	for _, g := range groupIDs {
		groups = append(groups, map[string]string{"groupid": g})
	}
	params := map[string]any{
		"host":   host,
		"name":   name,
		"groups": groups,
	}
	if len(macros) > 0 {
		macrosArr := make([]map[string]string, 0, len(macros))
		for k, v := range macros {
			macrosArr = append(macrosArr, map[string]string{"macro": k, "value": v})
		}
		params["macros"] = macrosArr
	}
	var result struct {
		TemplateIDs []string `json:"templateids"`
	}
	if err := c.callAuth(ctx, "template.create", params, &result); err != nil {
		return "", err
	}
	if len(result.TemplateIDs) == 0 {
		return "", errors.New("template.create returned no templateid")
	}
	return result.TemplateIDs[0], nil
}

func (c *Client) TemplateGetByID(ctx context.Context, id string) (*Template, error) {
	separateGroups, err := c.hasSeparateGroupTypes(ctx)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"templateids":  []string{id},
		"output":       []string{"templateid", "host", "name"},
		"selectMacros": "extend",
	}
	if separateGroups {
		params["selectTemplateGroups"] = []string{"groupid"}
	} else {
		params["selectGroups"] = []string{"groupid"}
	}
	var templates []Template
	if err := c.callAuth(ctx, "template.get", params, &templates); err != nil {
		return nil, err
	}
	if len(templates) == 0 {
		return nil, ErrNotFound
	}
	t := &templates[0]
	if len(t.TemplateGroups) > 0 {
		t.Groups = t.TemplateGroups
	}
	return t, nil
}

func (c *Client) TemplateIDsByNames(ctx context.Context, names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	for _, name := range names {
		id, err := c.templateIDByName(ctx, name)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

func (c *Client) templateIDByName(ctx context.Context, name string) (string, error) {
	// Priorite au nom interne "host" (cas le plus frequent dans Zabbix).
	paramsByHost := map[string]any{
		"output": []string{"templateid", "host", "name"},
		"filter": map[string]any{
			"host": []string{name},
		},
	}
	var hostMatches []Template
	if err := c.callAuth(ctx, "template.get", paramsByHost, &hostMatches); err != nil {
		return "", err
	}
	if len(hostMatches) == 1 {
		return hostMatches[0].TemplateID, nil
	}
	if len(hostMatches) > 1 {
		return "", fmt.Errorf("ambiguous template (host): %s", name)
	}

	paramsByName := map[string]any{
		"output": []string{"templateid", "host", "name"},
		"filter": map[string]any{
			"name": []string{name},
		},
	}
	var nameMatches []Template
	if err := c.callAuth(ctx, "template.get", paramsByName, &nameMatches); err != nil {
		return "", err
	}
	if len(nameMatches) == 0 {
		return "", fmt.Errorf("template not found: %s", name)
	}
	if len(nameMatches) > 1 {
		return "", fmt.Errorf("ambiguous template (name): %s", name)
	}
	return nameMatches[0].TemplateID, nil
}

func (c *Client) TemplateUpdate(ctx context.Context, id, host, name string, groupIDs []string, macros map[string]string) error {
	groups := make([]map[string]string, 0, len(groupIDs))
	for _, g := range groupIDs {
		groups = append(groups, map[string]string{"groupid": g})
	}
	params := map[string]any{
		"templateid": id,
		"host":       host,
		"name":       name,
		"groups":     groups,
	}
	// nil leaves the macros unchanged; an empty map removes them all.
	if macros != nil {
		macrosArr := make([]map[string]string, 0, len(macros))
		for k, v := range macros {
			macrosArr = append(macrosArr, map[string]string{"macro": k, "value": v})
		}
		params["macros"] = macrosArr
	}
	var ignored any
	return c.callAuth(ctx, "template.update", params, &ignored)
}

func (c *Client) TemplateDelete(ctx context.Context, id string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "template.delete", []string{id}, &ignored))
}

type Trigger struct {
	TriggerID   string `json:"triggerid"`
	Description string `json:"description"`
	Expression  string `json:"expression"`
	Priority    string `json:"priority"`
	Status      string `json:"status"`
}

func (c *Client) TriggerCreate(ctx context.Context, description, expression, priority string, enabled bool) (string, error) {
	params := map[string]any{
		"description": description,
		"expression":  expression,
		"priority":    priority,
		"status":      boolToStatus(enabled),
	}
	var result struct {
		TriggerIDs []string `json:"triggerids"`
	}
	if err := c.callAuth(ctx, "trigger.create", params, &result); err != nil {
		return "", err
	}
	if len(result.TriggerIDs) == 0 {
		return "", errors.New("trigger.create returned no triggerid")
	}
	return result.TriggerIDs[0], nil
}

func (c *Client) TriggerGetByID(ctx context.Context, id string) (*Trigger, error) {
	params := map[string]any{
		"triggerids":        []string{id},
		"output":            []string{"triggerid", "description", "expression", "priority", "status"},
		"expandExpression": true, // return last(/Host/key) instead of {itemid} to avoid config drift
	}
	var triggers []Trigger
	if err := c.callAuth(ctx, "trigger.get", params, &triggers); err != nil {
		return nil, err
	}
	if len(triggers) == 0 {
		return nil, ErrNotFound
	}
	return &triggers[0], nil
}

func (c *Client) TriggerUpdate(ctx context.Context, id, description, expression, priority string, enabled bool) error {
	params := map[string]any{
		"triggerid":   id,
		"description": description,
		"expression":  expression,
		"priority":    priority,
		"status":      boolToStatus(enabled),
	}
	var ignored any
	return c.callAuth(ctx, "trigger.update", params, &ignored)
}

// HostTrigger is a trigger of a host, possibly inherited from a template.
type HostTrigger struct {
	TriggerID   string `json:"triggerid"`
	Description string `json:"description"`
	Status      string `json:"status"`
	// TemplateID is the ID of the template trigger it is inherited from ("0" if not inherited).
	TemplateID string `json:"templateid"`
	Hosts      []struct {
		HostID string `json:"hostid"`
	} `json:"hosts"`
}

func (c *Client) hostTriggers(ctx context.Context, params map[string]any, expand bool) ([]HostTrigger, error) {
	params["output"] = []string{"triggerid", "description", "status", "templateid"}
	params["selectHosts"] = []string{"hostid"}
	if expand {
		params["expandDescription"] = true
	}
	var triggers []HostTrigger
	if err := c.callAuth(ctx, "trigger.get", params, &triggers); err != nil {
		return nil, err
	}
	return triggers, nil
}

// HostTriggerFind returns the trigger of a host with the given name, matched first as
// defined (e.g. in the template, with macros) and then with macros expanded.
func (c *Client) HostTriggerFind(ctx context.Context, hostID, name string) (*HostTrigger, error) {
	for _, expand := range []bool{false, true} {
		triggers, err := c.hostTriggers(ctx, map[string]any{"hostids": []string{hostID}}, expand)
		if err != nil {
			return nil, err
		}
		var matches []HostTrigger
		for _, t := range triggers {
			if t.Description == name {
				matches = append(matches, t)
			}
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("several triggers named %q on host %s", name, hostID)
		}
		if len(matches) == 1 {
			return &matches[0], nil
		}
	}
	return nil, fmt.Errorf("trigger %q not found on host %s: %w", name, hostID, ErrNotFound)
}

// HostTriggerGetByID returns a trigger with its host and template trigger ID.
func (c *Client) HostTriggerGetByID(ctx context.Context, id string) (*HostTrigger, error) {
	triggers, err := c.hostTriggers(ctx, map[string]any{"triggerids": []string{id}}, false)
	if err != nil {
		return nil, err
	}
	if len(triggers) == 0 {
		return nil, ErrNotFound
	}
	return &triggers[0], nil
}

// TriggerSetStatus enables or disables a trigger. Unlike other fields, the status of a
// trigger inherited from a template can be changed on the host.
func (c *Client) TriggerSetStatus(ctx context.Context, id string, enabled bool) error {
	var ignored any
	return c.callAuth(ctx, "trigger.update", map[string]any{"triggerid": id, "status": boolToStatus(enabled)}, &ignored)
}

func (c *Client) TriggerDelete(ctx context.Context, id string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "trigger.delete", []string{id}, &ignored))
}

// Item: 0=Zabbix agent, 1=SNMPv1, 2=SNMPv2c, 3=SNMPv3...
// ValueType : 0=float, 1=str, 2=log, 3=unsigned, 4=text
type Item struct {
	ItemID    string  `json:"itemid"`
	HostID    string  `json:"hostid"`
	Name      string  `json:"name"`
	Key       string  `json:"key_"`
	Type      FlexInt `json:"type"`
	ValueType FlexInt `json:"value_type"`
	SNMPOid   string  `json:"snmp_oid"`
	Units     string  `json:"units"`
	Delay     string  `json:"delay"`
	History   string  `json:"history"`
	Trends    string  `json:"trends"`
	Status    string  `json:"status"` // 0=enabled, 1=disabled
}

type ItemCreateRequest struct {
	HostID    string
	Name      string
	Key       string
	Type      int    // 2 = SNMPv2 agent
	ValueType int    // 3 = unsigned
	SNMPOid   string
	Units     string
	Delay     string // ex: "10m", "60s"
	History   string // ex: "90d"
	Trends    string // ex: "365d"
	DelayFlex string // flexible/scheduling intervals, ex: "50s/1-7,00:00-24:00" (see NormalizeDelayFlex)
	Enabled   bool
}

// Host interface type constants (Zabbix API).
const (
	HostInterfaceAgent = 1
	HostInterfaceSNMP  = 2
	HostInterfaceIPMI  = 3
	HostInterfaceJMX   = 4
)


const (
	ItemTypeZabbixAgent = 0
	ItemTypeTrapper     = 2
	ItemTypeSNMPAgent   = 20
	ItemTypeIPMI        = 12
	ItemTypeJMX         = 16
	ItemTypeSNMPTrap    = 17
	ItemTypeDependent   = 18
)

// ItemDefaultDelay returns the update interval used when none is configured: "0" for the item
// types that have none (trapper, SNMP trap, dependent), "10m" otherwise.
func ItemDefaultDelay(itemType int) string {
	switch itemType {
	case ItemTypeTrapper, ItemTypeSNMPTrap, ItemTypeDependent:
		return "0"
	}
	return "10m"
}

// ItemDefaultTrends returns the trends period used when none is configured: Zabbix keeps
// trends only for numeric values (float 0, unsigned 3), "0" is required for the others.
func ItemDefaultTrends(valueType int) string {
	if valueType == 0 || valueType == 3 {
		return "365d"
	}
	return "0"
}

// itemInterfaceTypes maps the item types that require a host interface to the interface type
// they use (Zabbix agent, SNMP, IPMI, JMX). Other item types need no interface, or accept any.
var itemInterfaceTypes = map[int]int{
	ItemTypeZabbixAgent: HostInterfaceAgent,
	ItemTypeIPMI:        HostInterfaceIPMI,
	ItemTypeJMX:         HostInterfaceJMX,
	ItemTypeSNMPTrap:    HostInterfaceSNMP,
	ItemTypeSNMPAgent:   HostInterfaceSNMP,
}

// interfaceIDForItem returns the interface an item of the given type must use on a host: the
// main interface of the matching type (any of that type otherwise). It returns "" when the item
// type needs no interface, and "0" for templates, which have no interfaces.
func (c *Client) interfaceIDForItem(ctx context.Context, hostID string, itemType int) (string, error) {
	ifaceType, ok := itemInterfaceTypes[itemType]
	if !ok {
		return "", nil
	}
	host, err := c.HostGetByID(ctx, hostID)
	if err != nil {
		if IsNotFound(err) {
			// A template: host.get does not return templates, and their items have no interface.
			return "0", nil
		}
		return "", err
	}
	found := ""
	for _, iface := range host.Interfaces {
		if iface.Type != ifaceType {
			continue
		}
		if iface.Main == 1 {
			return iface.InterfaceID, nil
		}
		if found == "" {
			found = iface.InterfaceID
		}
	}
	if found == "" {
		return "", fmt.Errorf("host %s has no %s interface, which items of type %d need", hostID, interfaceTypeName(ifaceType), itemType)
	}
	return found, nil
}

func interfaceTypeName(t int) string {
	switch t {
	case HostInterfaceAgent:
		return "Zabbix agent"
	case HostInterfaceSNMP:
		return "SNMP"
	case HostInterfaceIPMI:
		return "IPMI"
	case HostInterfaceJMX:
		return "JMX"
	}
	return strconv.Itoa(t)
}

// itemDelayParam builds the item "delay": the update interval followed by the flexible and
// scheduling intervals, separated by ";" (e.g. "10m;50s/1-5,09:00-18:00"), as Zabbix 3.4+ expects.
func itemDelayParam(delay, delayFlex string) any {
	flex := NormalizeDelayFlex(delayFlex)
	if flex == "" {
		if delay == "0" {
			return 0
		}
		return delay
	}
	return delay + ";" + flex
}

// SplitItemDelay splits an item "delay" returned by Zabbix into the update interval and the
// flexible/scheduling intervals.
func SplitItemDelay(delay string) (interval, flex string) {
	interval, flex, _ = strings.Cut(delay, ";")
	return interval, flex
}

// NormalizeDelayFlex returns flexible/scheduling intervals in Zabbix format
// ("50s/1-7,00:00-24:00;md1-5", entries separated by ";"). The older "50s;1-7,00:00-24:00"
// form (interval;period, used in this provider's documentation) is converted.
func NormalizeDelayFlex(flex string) string {
	flex = strings.TrimSpace(flex)
	if flex == "" || strings.Contains(flex, "/") {
		return flex
	}
	interval, period, ok := strings.Cut(flex, ";")
	if ok && !strings.Contains(period, ";") && isTimePeriod(period) {
		return interval + "/" + period
	}
	return flex
}

// isTimePeriod reports whether s looks like a Zabbix time period, e.g. "1-7,00:00-24:00" or "1,8:00-17:00".
func isTimePeriod(s string) bool {
	days, hours, ok := strings.Cut(s, ",")
	if !ok || days == "" || !strings.Contains(hours, ":") || !strings.Contains(hours, "-") {
		return false
	}
	for _, r := range days {
		if (r < '1' || r > '7') && r != '-' {
			return false
		}
	}
	return true
}

// itemParams builds the item.create / item.update parameters shared by both methods.
func (c *Client) itemParams(ctx context.Context, req ItemCreateRequest) (map[string]any, error) {
	params := map[string]any{
		"name":       req.Name,
		"key_":       req.Key,
		"type":       req.Type,
		"value_type": req.ValueType,
		"delay":      itemDelayParam(req.Delay, req.DelayFlex),
		"history":    req.History,
		"trends":     req.Trends,
		// Always sent, so that removing units clears them.
		"units":  req.Units,
		"status": strconv.Itoa(boolToStatus(req.Enabled)),
	}
	if req.Type == ItemTypeSNMPAgent {
		snmpOID := strings.TrimSpace(req.SNMPOid)
		if snmpOID == "" {
			return nil, errors.New("snmp_oid is required for SNMP agent items (type 20)")
		}
		params["snmp_oid"] = snmpOID
	}
	interfaceID, err := c.interfaceIDForItem(ctx, req.HostID, req.Type)
	if err != nil {
		return nil, fmt.Errorf("could not resolve the item interface: %w", err)
	}
	if interfaceID != "" {
		params["interfaceid"] = interfaceID
	}
	return params, nil
}

func (c *Client) ItemCreate(ctx context.Context, req ItemCreateRequest) (string, error) {
	params, err := c.itemParams(ctx, req)
	if err != nil {
		return "", err
	}
	params["hostid"] = req.HostID
	var result struct {
		ItemIDs []string `json:"itemids"`
	}
	if err := c.callAuth(ctx, "item.create", params, &result); err != nil {
		return "", err
	}
	if len(result.ItemIDs) == 0 {
		return "", errors.New("item.create returned no itemid")
	}
	return result.ItemIDs[0], nil
}

func (c *Client) ItemGetByID(ctx context.Context, id string) (*Item, error) {
	params := map[string]any{
		"itemids": []string{id},
		"output":  []string{"itemid", "hostid", "name", "key_", "type", "value_type", "snmp_oid", "units", "delay", "history", "trends", "status"},
	}
	var items []Item
	if err := c.callAuth(ctx, "item.get", params, &items); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	return &items[0], nil
}

func (c *Client) ItemUpdate(ctx context.Context, itemID string, req ItemCreateRequest) error {
	params, err := c.itemParams(ctx, req)
	if err != nil {
		return err
	}
	params["itemid"] = itemID
	var ignored any
	return c.callAuth(ctx, "item.update", params, &ignored)
}

func (c *Client) ItemDelete(ctx context.Context, id string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "item.delete", []string{id}, &ignored))
}

func StatusToEnabled(status string) bool {
	value, err := strconv.Atoi(status)
	if err != nil {
		return false
	}
	return value == 0
}

func boolToStatus(enabled bool) int {
	if enabled {
		return 0
	}
	return 1
}

// --- Action (trigger notifications, e.g. send email) ---

// flexString unmarshals JSON number or string into string (API may return conditiontype/operator as number).
type flexString string

func (s *flexString) UnmarshalJSON(data []byte) error {
	var n int
	if err := json.Unmarshal(data, &n); err == nil {
		*s = flexString(strconv.Itoa(n))
		return nil
	}
	var str string
	if err := json.Unmarshal(data, &str); err != nil {
		return err
	}
	*s = flexString(str)
	return nil
}

// ActionCondition for 6.4 (top-level) or 7.x (inside filter).
type ActionCondition struct {
	ConditionType flexString `json:"conditiontype"`
	Operator      flexString `json:"operator"`
	Value         string     `json:"value"`
}

// Action object (trigger-based, eventsource=0). Zabbix 7.x returns filter.conditions, 6.4 returns conditions at root.
type Action struct {
	ActionID     string `json:"actionid"`
	Name         string `json:"name"`
	EventSource  string `json:"eventsource"` // "0" = trigger
	EvalType     string `json:"evaltype"`
	Status       string `json:"status"` // "0"=enabled, "1"=disabled
	EscPeriod    string `json:"esc_period"`
	DefShortData string `json:"def_shortdata"`
	DefLongData  string `json:"def_longdata"`
	Conditions   []ActionCondition `json:"conditions,omitempty"` // 6.4
	Filter       *struct {
		Conditions []ActionCondition `json:"conditions"`
		EvalType   string            `json:"evaltype"`
		Formula    string            `json:"formula"`
	} `json:"filter,omitempty"` // 7.x
	Operations []struct {
		OperationType string `json:"operationtype"`
		OpmessageGrp  []struct {
			UsrgrpID string `json:"usrgrpid"`
		} `json:"opmessage_grp,omitempty"`
		OpmessageUsr []struct {
			UserID string `json:"userid"`
		} `json:"opmessage_usr,omitempty"`
		Opmessage *struct {
			DefaultMsg string `json:"default_msg"`
			Subject    string `json:"subject"`
			Message    string `json:"message"`
		} `json:"opmessage,omitempty"`
	} `json:"operations"`
}

// ActionCreateRequest for trigger-based action (send message to user groups and/or users).
type ActionCreateRequest struct {
	Name              string
	UserGroupIDs      []string // usrgrpid list
	UserIDs           []string // optional: userid list (e.g. fst-audiovisuel)
	Subject           string   // opmessage subject
	Message           string   // opmessage message
	Enabled           bool
	EscPeriod         string   // e.g. "1h", "60s"
	HostGroupIDs      []string // optional: restrict to hosts in these host groups (conditiontype 0)
	TriggerNameLike   []string // optional: restrict to triggers whose name contains any of these
}

// actionParams builds the filter, operations, status and escalation period shared by
// action.create and action.update.
//
// Conditions: one per host group (conditiontype 0) and one per trigger name pattern
// (conditiontype 3, "contains"). With more than one condition they are combined with OR
// (evaltype 2): the action fires for any host in one of the groups, or for any trigger whose
// name matches one of the patterns. Without conditions, it fires for every trigger problem.
//
// The message is sent to the user groups and users with the configured subject and message
// (default_msg 0), not the media type defaults.
func actionParams(req ActionCreateRequest) map[string]any {
	conditions := make([]map[string]any, 0)
	for _, gid := range req.HostGroupIDs {
		if gid == "" {
			continue
		}
		conditions = append(conditions, map[string]any{"conditiontype": 0, "operator": 0, "value": gid})
	}
	for _, pat := range req.TriggerNameLike {
		if pat == "" {
			continue
		}
		conditions = append(conditions, map[string]any{"conditiontype": 3, "operator": 2, "value": pat})
	}
	// No condition: the action applies to every trigger problem.
	evaltype := 0
	if len(conditions) == 1 {
		evaltype = 1
	} else if len(conditions) > 1 {
		evaltype = 2 // OR between all conditions
	}
	opmessageGrp := make([]map[string]string, 0, len(req.UserGroupIDs))
	for _, gid := range req.UserGroupIDs {
		opmessageGrp = append(opmessageGrp, map[string]string{"usrgrpid": gid})
	}
	opmessageUsr := make([]map[string]string, 0, len(req.UserIDs))
	for _, uid := range req.UserIDs {
		if uid != "" {
			opmessageUsr = append(opmessageUsr, map[string]string{"userid": uid})
		}
	}
	op := map[string]any{
		"operationtype": "0",
		"opmessage_grp": opmessageGrp,
		"opmessage": map[string]string{
			"default_msg": "0",
			"subject":     req.Subject,
			"message":     req.Message,
		},
	}
	if len(opmessageUsr) > 0 {
		op["opmessage_usr"] = opmessageUsr
	}
	status := "1"
	if req.Enabled {
		status = "0"
	}
	escPeriod := req.EscPeriod
	if escPeriod == "" {
		escPeriod = "1h"
	}
	return map[string]any{
		"filter":     map[string]any{"conditions": conditions, "evaltype": evaltype},
		"status":     status,
		"esc_period": escPeriod,
		"operations": []map[string]any{op},
	}
}

func (c *Client) ActionCreate(ctx context.Context, req ActionCreateRequest) (string, error) {
	params := actionParams(req)
	params["name"] = req.Name
	params["eventsource"] = "0"
	var result struct {
		ActionIDs []string `json:"actionids"`
	}
	if err := c.callAuth(ctx, "action.create", params, &result); err != nil {
		return "", err
	}
	if len(result.ActionIDs) == 0 {
		return "", errors.New("action.create returned no actionid")
	}
	return result.ActionIDs[0], nil
}

func (c *Client) ActionGetByID(ctx context.Context, id string) (*Action, error) {
	params := map[string]any{
		"actionids":        []string{id},
		"output":           "extend",
		"selectFilter":     "extend",
		"selectConditions": "extend",
		"selectOperations": "extend",
	}
	var actions []Action
	if err := c.callAuth(ctx, "action.get", params, &actions); err != nil {
		return nil, err
	}
	if len(actions) == 0 {
		return nil, ErrNotFound
	}
	return &actions[0], nil
}

func (c *Client) ActionUpdate(ctx context.Context, id string, req ActionCreateRequest) error {
	params := actionParams(req)
	params["actionid"] = id
	params["name"] = req.Name
	var ignored any
	return c.callAuth(ctx, "action.update", params, &ignored)
}

func (c *Client) ActionDelete(ctx context.Context, id string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "action.delete", []string{id}, &ignored))
}

// --- User group (for action recipients) ---

type UserGroup struct {
	UsrgrpID string `json:"usrgrpid"`
	Name     string `json:"name"`
	Rights   []struct {
		ID         string `json:"id"`         // host group id
		Permission string `json:"permission"` // "2"=Read, "3"=Read-write
	} `json:"rights,omitempty"`
	// Zabbix 6.2+ (selectHostGroupRights).
	HostGroupRights []struct {
		ID         string `json:"id"`
		Permission string `json:"permission"`
	} `json:"hostgroup_rights,omitempty"`
}

// userGroupRightsField returns the usergroup parameter holding host group permissions:
// "rights" before 6.2, "hostgroup_rights" since 6.2 ("rights" was removed in 7.2).
func (c *Client) userGroupRightsField(ctx context.Context) (string, error) {
	separateGroups, err := c.hasSeparateGroupTypes(ctx)
	if err != nil {
		return "", err
	}
	if separateGroups {
		return "hostgroup_rights", nil
	}
	return "rights", nil
}

func (c *Client) UserGroupGetByID(ctx context.Context, id string) (*UserGroup, error) {
	separateGroups, err := c.hasSeparateGroupTypes(ctx)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"usrgrpids": []string{id},
		"output":    []string{"usrgrpid", "name"},
	}
	if separateGroups {
		params["selectHostGroupRights"] = "extend"
	} else {
		params["selectRights"] = "extend"
	}
	var groups []UserGroup
	if err := c.callAuth(ctx, "usergroup.get", params, &groups); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, ErrNotFound
	}
	g := &groups[0]
	if len(g.HostGroupRights) > 0 {
		g.Rights = g.HostGroupRights
	}
	return g, nil
}

// UserGroupIDsByNames returns usergroup IDs for the given names (e.g. "Zabbix administrators").
func (c *Client) UserGroupIDsByNames(ctx context.Context, names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	for _, name := range names {
		params := map[string]any{
			"output": []string{"usrgrpid", "name"},
			"filter": map[string]any{"name": []string{name}},
		}
		var groups []UserGroup
		if err := c.callAuth(ctx, "usergroup.get", params, &groups); err != nil {
			return nil, err
		}
		if len(groups) == 0 {
			return nil, fmt.Errorf("user group not found: %s", name)
		}
		if len(groups) > 1 {
			return nil, fmt.Errorf("ambiguous user group: %s", name)
		}
		out = append(out, groups[0].UsrgrpID)
	}
	return out, nil
}

// Permission for host group access: "2" = Read, "3" = Read-write
const UsergroupPermissionRead = "2"

func (c *Client) UserGroupCreate(ctx context.Context, name string, hostGroupReadIDs []string) (string, error) {
	rightsField, err := c.userGroupRightsField(ctx)
	if err != nil {
		return "", err
	}
	params := map[string]any{"name": name}
	if len(hostGroupReadIDs) > 0 {
		rights := make([]map[string]string, 0, len(hostGroupReadIDs))
		for _, gid := range hostGroupReadIDs {
			if gid != "" {
				rights = append(rights, map[string]string{"id": gid, "permission": UsergroupPermissionRead})
			}
		}
		if len(rights) > 0 {
			params[rightsField] = rights
		}
	}
	var result struct {
		UsrgrpIDs []string `json:"usrgrpids"`
	}
	if err := c.callAuth(ctx, "usergroup.create", params, &result); err != nil {
		return "", err
	}
	if len(result.UsrgrpIDs) == 0 {
		return "", errors.New("usergroup.create returned no usrgrpid")
	}
	return result.UsrgrpIDs[0], nil
}

// UserGroupUpdate updates the user group. Pass nil for hostGroupReadIDs to leave rights unchanged.
func (c *Client) UserGroupUpdate(ctx context.Context, id, name string, hostGroupReadIDs []string) error {
	rightsField, err := c.userGroupRightsField(ctx)
	if err != nil {
		return err
	}
	params := map[string]any{"usrgrpid": id, "name": name}
	if hostGroupReadIDs != nil {
		rights := make([]map[string]string, 0, len(hostGroupReadIDs))
		for _, gid := range hostGroupReadIDs {
			if gid != "" {
				rights = append(rights, map[string]string{"id": gid, "permission": UsergroupPermissionRead})
			}
		}
		params[rightsField] = rights
	}
	var ignored any
	return c.callAuth(ctx, "usergroup.update", params, &ignored)
}

func (c *Client) UserGroupDelete(ctx context.Context, id string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "usergroup.delete", []string{id}, &ignored))
}

// UserCreateRequest for creating a Zabbix user (e.g. for notifications).
type UserCreateRequest struct {
	Username   string
	Name       string // display name
	Password   string
	UserGrpIDs []string // must contain at least one group
	RoleID     string   // "1"=User, "2"=Admin, "3"=Super admin
	Email      string   // if set, the user's medias are replaced by one Email media (mediatypeid 1)
	ClearEmail bool     // update only: remove the user's medias (the email was removed from the configuration)
}

func (c *Client) UserCreate(ctx context.Context, req UserCreateRequest) (string, error) {
	usrgrps := make([]map[string]string, 0, len(req.UserGrpIDs))
	for _, gid := range req.UserGrpIDs {
		usrgrps = append(usrgrps, map[string]string{"usrgrpid": gid})
	}
	params := map[string]any{
		"username": req.Username,
		"name":     req.Name,
		"usrgrps":  usrgrps,
		"roleid":   req.RoleID,
	}
	if req.RoleID == "" {
		params["roleid"] = "1"
	}
	if req.Password != "" {
		params["passwd"] = req.Password
	}
	if req.Email != "" {
		params["medias"] = []map[string]any{
			{
				"mediatypeid": "1",
				"sendto":      []string{req.Email},
				"active":      1,
				"severity":    63,
				"period":      "1-7,00:00-24:00",
			},
		}
	}
	var result struct {
		UserIDs []string `json:"userids"`
	}
	if err := c.callAuth(ctx, "user.create", params, &result); err != nil {
		return "", err
	}
	if len(result.UserIDs) == 0 {
		return "", errors.New("user.create returned no userid")
	}
	return result.UserIDs[0], nil
}

func (c *Client) UserGetByID(ctx context.Context, id string) (*User, error) {
	params := map[string]any{
		"userids":        []string{id},
		"output":         "extend",
		"selectMedias":   "extend",
		"selectUsrgrps":  "extend",
	}
	var users []User
	if err := c.callAuth(ctx, "user.get", params, &users); err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, ErrNotFound
	}
	return &users[0], nil
}

type sendToString string

func (s *sendToString) UnmarshalJSON(data []byte) error {
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		if len(arr) > 0 {
			*s = sendToString(arr[0])
		}
		return nil
	}
	var str string
	if err := json.Unmarshal(data, &str); err != nil {
		return err
	}
	*s = sendToString(str)
	return nil
}

type User struct {
	UserID   string `json:"userid"`
	Username string `json:"username"`
	Name     string `json:"name"`
	RoleID   string `json:"roleid"`
	Medias   []struct {
		MediaTypeID string       `json:"mediatypeid"`
		SendTo      sendToString `json:"sendto"`
	} `json:"medias,omitempty"`
	Usrgrps []struct {
		UsrgrpID string `json:"usrgrpid"`
	} `json:"usrgrps,omitempty"`
}

func (c *Client) UserUpdate(ctx context.Context, userID string, req UserCreateRequest) error {
	usrgrps := make([]map[string]string, 0, len(req.UserGrpIDs))
	for _, gid := range req.UserGrpIDs {
		usrgrps = append(usrgrps, map[string]string{"usrgrpid": gid})
	}
	params := map[string]any{
		"userid":   userID,
		"username": req.Username,
		"name":     req.Name,
		"usrgrps":  usrgrps,
		"roleid":   req.RoleID,
	}
	if req.RoleID == "" {
		params["roleid"] = "1"
	}
	if req.Password != "" {
		params["passwd"] = req.Password
	}
	if req.Email != "" {
		params["medias"] = []map[string]any{
			{
				"mediatypeid": "1",
				"sendto":      []string{req.Email},
				"active":      1,
				"severity":    63,
				"period":      "1-7,00:00-24:00",
			},
		}
	} else if req.ClearEmail {
		params["medias"] = []any{}
	}
	var ignored any
	return c.callAuth(ctx, "user.update", params, &ignored)
}

func (c *Client) UserDelete(ctx context.Context, id string) error {
	var ignored any
	return deleteResult(c.callAuth(ctx, "user.delete", []string{id}, &ignored))
}

