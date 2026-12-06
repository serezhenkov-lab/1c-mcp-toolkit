package main

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sync/atomic"
	"testing"
)

func TestDBGSRequestUsesInfobaseAlias(t *testing.T) {
	for _, test := range []struct{ configured, want string }{
		{"", "DefAlias"},
		{"COPY_UPP_TEST_7", "COPY_UPP_TEST_7"},
		{"Тест & проверка", "Тест & проверка"},
	} {
		t.Run(test.want, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Alias string `xml:"infoBaseAlias"`
				}
				if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				if request.Alias != test.want {
					t.Errorf("alias = %q, want %q", request.Alias, test.want)
				}
				_, _ = io.WriteString(w, "<response/>")
			}))
			defer server.Close()
			session := dbgsSession{client: dbgsClient{endpoint: server.URL, alias: test.configured, http: server.Client()}}
			if _, err := session.targets(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDebugLocalsFromResponseAndEvent(t *testing.T) {
	const target = "e37e1d3c-4c8c-498d-ac22-0b2d8e29babc"
	const calculations = `<calc:evalResultState>correctly</calc:evalResultState>
		<calc:expressionResultID>%s</calc:expressionResultID>
		<calc:resultValueInfo><calc:typeCode>100</calc:typeCode></calc:resultValueInfo>
		<calc:calculationResult>
			<calc:valueOfContextPropInfo>
				<calc:propInfo><calc:propName>Удвоено</calc:propName></calc:propInfo>
				<calc:valueInfo><calc:typeName>Число</calc:typeName><calc:pres>NDI=</calc:pres></calc:valueInfo>
			</calc:valueOfContextPropInfo>
			<calc:valueOfContextPropInfo>
				<calc:propInfo><calc:propName>Описание</calc:propName></calc:propInfo>
				<calc:valueInfo><calc:typeName>Строка</calc:typeName><calc:pres>IlBJTE9ULU9LIg==</calc:pres></calc:valueInfo>
			</calc:valueOfContextPropInfo>
		</calc:calculationResult>`
	const response = "\xef\xbb\xbf" + `<response xmlns:r="http://v8.1c.ru/8.3/debugger/debugRDBGRequestResponse" xmlns:calc="http://v8.1c.ru/8.3/debugger/debugCalculations">%s</response>`

	for _, delivery := range []string{"response", "event"} {
		t.Run(delivery, func(t *testing.T) {
			ids := make(chan string, 1)
			var polled atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch command := r.URL.Query().Get("cmd"); command {
				case "evalLocalVariables":
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						http.Error(w, "could not read request", 400)
						return
					}
					match := regexp.MustCompile(`<calc:expressionResultID>([^<]+)</calc:expressionResultID>`).FindSubmatch(body)
					if len(match) != 2 {
						t.Error("missing expression ID")
						http.Error(w, "missing expression ID", 400)
						return
					}
					id := string(match[1])
					if delivery == "response" {
						fmt.Fprintf(w, response, "<r:result>"+fmt.Sprintf(calculations, id)+"</r:result>")
					} else {
						ids <- id
						fmt.Fprintf(w, response, "")
					}
				case "pingDebugUIParams":
					if delivery != "event" {
						t.Error("unexpected poll after a complete response")
						http.Error(w, "unexpected poll", 400)
						return
					}
					if !polled.Swap(true) {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					id := <-ids
					event := "<r:result><cmdID>exprEvaluated</cmdID><targetID><id>" + target +
						"</id></targetID><evalExprResBaseData>%s</evalExprResBaseData></r:result>"
					fmt.Fprintf(w, response, fmt.Sprintf(event, fmt.Sprintf(calculations, "stale"))+
						fmt.Sprintf(event, fmt.Sprintf(calculations, id)))
				default:
					t.Errorf("unexpected command %q", command)
					http.Error(w, "unexpected command", 400)
				}
			}))
			defer server.Close()
			d := localDebugger{
				session: &dbgsSession{
					client: dbgsClient{endpoint: server.URL, http: server.Client()},
					target: dbgsTarget{ID: target},
				},
				frames: []dbgsFrame{{Line: 9}},
			}
			result, err := d.variables(t.Context(), nil, struct{}{})
			if err != nil {
				t.Fatal(err)
			}
			want := []debugVariable{
				{Name: "Удвоено", Type: "Число", Value: "42"},
				{Name: "Описание", Type: "Строка", Value: `"PILOT-OK"`},
			}
			if result.Delivery != delivery || result.Frame.Line != 9 || !reflect.DeepEqual(result.Variables, want) {
				t.Fatalf("unexpected result: %+v", result)
			}
		})
	}
}

func TestDebugSelectClientBySessionNumber(t *testing.T) {
	const first = "e37e1d3c-4c8c-498d-ac22-0b2d8e29babc"
	const second = "ca8688ce-5167-47e1-a795-ad5914c4d414"
	const another = "cec17c0e-9ff6-47d0-b8d5-0b02431a2b64"
	targetXML := func(id string, number int, kind string) string {
		return fmt.Sprintf("<item><targetID><id>%s</id><seanceNo>%d</seanceNo><targetType>%s</targetType></targetID></item>", id, number, kind)
	}
	for _, tc := range []struct {
		name      string
		extra     string
		number    int
		want      string
		wantError bool
	}{
		{name: "one matching client", number: 2, want: second},
		{name: "session absent", number: 3, wantError: true},
		{name: "duplicate client session", number: 2, extra: targetXML(another, 2, "Client"), wantError: true},
		{name: "standalone rejects ambiguity", number: 0, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("cmd") != "getDbgAllTargetStates" {
					t.Error("unexpected dbgs command")
				}
				io.WriteString(w, "<response>"+targetXML(first, 1, "Client")+targetXML(second, 2, "ManagedClient")+
					targetXML(another, 2, "Server")+tc.extra+"</response>")
			}))
			defer server.Close()
			session := dbgsSession{client: dbgsClient{endpoint: server.URL, http: server.Client()}}
			got, err := session.findClient(t.Context(), tc.number)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected selection error, got %+v", got)
				}
			} else if err != nil || got.ID != tc.want || got.Number != tc.number {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}
