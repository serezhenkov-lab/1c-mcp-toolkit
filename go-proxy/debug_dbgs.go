package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	dbgsRequestNS     = "http://v8.1c.ru/8.3/debugger/debugRDBGRequestResponse"
	dbgsDataNS        = "http://v8.1c.ru/8.3/debugger/debugBaseData"
	dbgsBreakpointNS  = "http://v8.1c.ru/8.3/debugger/debugBreakpoints"
	dbgsCalculationNS = "http://v8.1c.ru/8.3/debugger/debugCalculations"
	dbgsCommonModule  = "d5963243-262e-4398-b4d7-fb16d06484f6"
	dbgsMaxResponse   = 4 << 20
	dbgsMaxPing       = 16 << 20
)

type dbgsClient struct {
	// Optional additional constraint for a registered polling form. Called
	// under the debugger mutex, before any client or server attachment.
	checkClient   func(dbgsTarget) error
	endpoint      string
	alias         string
	clusterServer bool
	http          *http.Client
}

func newDBGSClient(port int) dbgsClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return dbgsClient{
		endpoint: "http://127.0.0.1:" + strconv.Itoa(port) + "/e1crdbg/rdbg",
		http: &http.Client{
			Transport: transport,
			Timeout:   8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

type dbgsSession struct {
	measure  *measurement
	client   dbgsClient
	debugger string
	target   dbgsTarget
}

type dbgsTarget struct {
	ID        string `xml:"id" json:"target_id"`
	Type      string `xml:"targetType" json:"target_type"`
	Number    int    `xml:"seanceNo" json:"session_number"`
	SessionID string `xml:"seanceId" json:"-"`
	BaseID    string `xml:"infoBaseInstanceID" json:"-"`
	Alias     string `xml:"infoBaseAlias" json:"-"`
}

type dbgsModule struct {
	Type       string `xml:"type" json:"type,omitempty"`
	ObjectID   string `xml:"objectID" json:"object_id"`
	PropertyID string `xml:"propertyID" json:"property_id"`
	URL        string `xml:"URL" json:"url,omitempty"`
}

type dbgsFrame struct {
	Module dbgsModule `xml:"moduleID" json:"module"`
	Line   int        `xml:"lineNo" json:"line"`
}

type dbgsEvaluation struct {
	ID    string `xml:"expressionResultID"`
	State string `xml:"evalResultState"`
	Props []struct {
		Name string `xml:"propInfo>propName"`
		Type string `xml:"valueInfo>typeName"`
		Pres string `xml:"valueInfo>pres"`
	} `xml:"calculationResult>valueOfContextPropInfo"`
}

type dbgsEvent struct {
	MeasureStr string         `xml:"measureStr"`
	Measure    *measurePacket `xml:"measure"`
	Kind       string         `xml:"cmdID"`
	Target     dbgsTarget     `xml:"targetID"`
	Frames     []dbgsFrame    `xml:"callStack"`
	Evaluation dbgsEvaluation `xml:"evalExprResBaseData"`
}

func (c dbgsClient) post(ctx context.Context, query url.Values, body string, response any) error {
	command := query.Get("cmd")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"?"+query.Encode(), strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	req.Header.Set("Accept", "application/xml")
	req.Header.Set("User-Agent", "1CV8")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("dbgs %s: %w", command, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent && command == "pingDebugUIParams" {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("dbgs %s: HTTP %d", command, resp.StatusCode)
	}
	limit := dbgsResponseLimit(command)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return fmt.Errorf("dbgs %s: %w", command, err)
	}
	if len(raw) > limit {
		return fmt.Errorf("dbgs %s: response exceeds %d bytes", command, limit)
	}
	raw = bytes.TrimSpace(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}))
	if len(raw) > 0 {
		if err := xml.Unmarshal(raw, response); err != nil {
			return fmt.Errorf("dbgs %s: %w", command, err)
		}
	}
	return nil
}

func dbgsResponseLimit(command string) int {
	if command == "pingDebugUIParams" {
		return dbgsMaxPing
	}
	return dbgsMaxResponse
}

func (s *dbgsSession) request(ctx context.Context, command, payload string, response any) error {
	alias := s.client.alias
	if alias == "" {
		alias = "DefAlias"
	}
	var escapedAlias bytes.Buffer
	_ = xml.EscapeText(&escapedAlias, []byte(alias))
	body := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<request xmlns="` + dbgsRequestNS + `" xmlns:bd="` + dbgsDataNS +
		`" xmlns:calc="` + dbgsCalculationNS + `" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">` +
		`<infoBaseAlias>` + escapedAlias.String() + `</infoBaseAlias><idOfDebuggerUI>` + s.debugger +
		`</idOfDebuggerUI>` + payload + `</request>`
	return s.client.post(ctx, url.Values{"cmd": {command}}, body, response)
}

func (s *dbgsSession) command(ctx context.Context, command, payload string) error {
	var response struct {
		XMLName xml.Name `xml:"response"`
		Result  string   `xml:"result"`
	}
	if err := s.request(ctx, command, payload, &response); err != nil {
		return err
	}
	result := strings.TrimSpace(response.Result)
	switch {
	case result == "", result == "ok", result == "success":
		return nil
	case command == "attachDebugUI" && result == "registered":
		return nil
	case command == "detachDebugUI" && (result == "1" || result == "unregistered"):
		return nil
	}
	return fmt.Errorf("dbgs %s: %s", command, result)
}

func (s *dbgsSession) targets(ctx context.Context) ([]dbgsTarget, error) {
	var response struct {
		XMLName xml.Name     `xml:"response"`
		Targets []dbgsTarget `xml:"item>targetID"`
	}
	err := s.request(ctx, "getDbgAllTargetStates", "", &response)
	return response.Targets, err
}

func (s *dbgsSession) ping(ctx context.Context) ([]dbgsEvent, error) {
	var response struct {
		XMLName xml.Name    `xml:"response"`
		Events  []dbgsEvent `xml:"result"`
	}
	query := url.Values{"cmd": {"pingDebugUIParams"}, "dbgui": {s.debugger}}
	err := s.client.post(ctx, query, "", &response)
	if err == nil && s.measure != nil {
		for _, event := range response.Events {
			s.measure.accept(event)
		}
	}
	return response.Events, err
}

func (s *dbgsSession) attachTarget(ctx context.Context) error {
	return s.command(ctx, "attachDetachDbgTargets",
		`<attach>true</attach><id xsi:type="bd:DebugTargetIdLight"><bd:id>`+s.target.ID+`</bd:id></id>`)
}

func (s *dbgsSession) setBreakpoint(ctx context.Context, objectID string, line int) error {
	breakpoint := fmt.Sprintf(`<moduleBPInfo xmlns="%s"><id><bd:type>ConfigModule</bd:type><bd:URL></bd:URL><bd:extensionName></bd:extensionName><bd:objectID>%s</bd:objectID><bd:propertyID>%s</bd:propertyID><bd:extId>0</bd:extId></id><bpInfo><line>%d</line><isActive>true</isActive><breakOnCondition>false</breakOnCondition><condition></condition><breakOnParentMethod>false</breakOnParentMethod><parentMethod></parentMethod><breakOnHitCount>false</breakOnHitCount><hitCountVariant>0</hitCountVariant><hitCount>1</hitCount><temp>false</temp></bpInfo></moduleBPInfo>`, dbgsBreakpointNS, objectID, dbgsCommonModule, line)
	return s.command(ctx, "setBreakpoints", "<bpWorkspace>"+breakpoint+"</bpWorkspace>")
}

func (s *dbgsSession) resume(ctx context.Context) error {
	return s.command(ctx, "step", s.targetXML()+"<action>Continue</action><simple>false</simple>")
}

func (s *dbgsSession) targetXML() string {
	return `<targetID xsi:type="bd:DebugTargetIdLight"><bd:id>` + s.target.ID + `</bd:id></targetID>`
}

func (s *dbgsSession) evaluateLocals(ctx context.Context, id string) (dbgsEvaluation, error) {
	body := `<calcWaitingTime>5000</calcWaitingTime>` + s.targetXML() +
		`<expr xsi:type="calc:CalculationSourceDataStorage"><calc:stackLevel>0</calc:stackLevel>` +
		`<calc:srcCalcInfo><calc:expressionResultID>` + id +
		`</calc:expressionResultID><calc:interfaces>context</calc:interfaces></calc:srcCalcInfo>` +
		`<calc:presOptions><calc:maxTextSize>307200</calc:maxTextSize><calc:stopOnFirstEOL>false</calc:stopOnFirstEOL></calc:presOptions></expr>`
	var response struct {
		XMLName    xml.Name       `xml:"response"`
		Evaluation dbgsEvaluation `xml:"result"`
	}
	err := s.request(ctx, "evalLocalVariables", body, &response)
	return response.Evaluation, err
}

type debugVariable struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

func (e dbgsEvaluation) locals() ([]debugVariable, error) {
	if e.State != "correctly" {
		return nil, fmt.Errorf("dbgs local variable evaluation state %q", e.State)
	}
	variables := make([]debugVariable, 0, len(e.Props))
	for _, prop := range e.Props {
		value, err := base64.StdEncoding.DecodeString(prop.Pres)
		if err != nil {
			return nil, fmt.Errorf("dbgs local variable %q: invalid presentation: %w", prop.Name, err)
		}
		variables = append(variables, debugVariable{Name: prop.Name, Type: prop.Type, Value: string(value)})
	}
	return variables, nil
}
