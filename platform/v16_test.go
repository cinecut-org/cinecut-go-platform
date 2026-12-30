package platform

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type anOrder struct {
	Plan   string            `json:"planId"`
	Amount int               `json:"amount"`
	Kind   strict            `json:"kind"`
	At     LocalTime         `json:"at"`
	Lines  []struct{ N int } `json:"lines"`
	Notes  map[string]string `json:"notes"`
}

// strict is a type that reads itself, as commerce's enums do.
type strict string

func (s *strict) UnmarshalJSON(b []byte) error {
	var text string
	if err := json.Unmarshal(b, &text); err != nil {
		return err
	}
	if text != "A" && text != "B" {
		return &json.UnmarshalTypeError{Value: "string", Type: reflect.TypeFor[strict]()}
	}
	*s = strict(text)
	return nil
}

func plainly(body string) (int, string, anOrder) {
	w, r := httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(body))
	var v anOrder
	if DecodeJSON(w, r, &v) {
		return 200, "", v
	}
	return w.Code, w.Body.String(), v
}

func TestABodyThatCanBeReadInTwoWaysIsRefused(t *testing.T) {
	const twice, wrong, text = "same field twice", "wrong type", "not valid UTF-8"
	for body, says := range map[string]string{
		`{"planId":"a","planId":"b"}`:                       twice,
		`{"planId":"a","PlanID":"b"}`:                       twice, // both would be the plan
		`{"planId":"a","amount":1,"unknown":1,"unknown":2}`: twice,
		`{"unknown":{"x":1,"x":2}}`:                         twice,
		`{"notes":{"a":"1","a":"2"}}`:                       twice,
		`{"lines":[{"N":1},{"N":1,"n":2}]}`:                 twice,
		"{\"planId\":\"a\xff\"}":                            text,
		"{\"unknown\":\"\xc3\x28\"}":                        text,
		`{"amount":"1"}`:                                    wrong,
		`{"kind":"C"}`:                                      wrong,
		`{"lines":{}}`:                                      wrong,
		`{"planId":`:                                        "not valid JSON",
		`[]`:                                                wrong,
	} {
		if code, answer, _ := plainly(body); code != 400 || !strings.Contains(answer, says) || !strings.Contains(answer, `"INVALID_INPUT"`) {
			t.Errorf("%s: %d %s", body, code, answer)
		}
	}
}

func TestEverythingElseIsReadAsBefore(t *testing.T) {
	for _, body := range []string{
		`{"planId":"தமிழ் 🎬","amount":5,"kind":"B","at":"2026-12-30T10:00:00","lines":[{"N":1},{"N":2}],"notes":{"a":"1","A":"2"},"extra":[1,{"x":null}]}`,
		`{"PLANID":"any case","Amount":7}`,
		`{"planId":null,"amount":null,"at":null,"lines":null,"notes":null}`,
		`{"planId":"lone \ud800 half","notes":{}}`,
		`{}`,
	} {
		var before anOrder
		if err := json.Unmarshal([]byte(body), &before); err != nil {
			t.Fatal(body, err)
		}
		code, answer, now := plainly(body)
		a, _ := json.Marshal(before)
		b, _ := json.Marshal(now)
		if code != 200 || string(a) != string(b) {
			t.Errorf("%s: %d %s\n%s\n%s", body, code, answer, a, b)
		}
	}
}

func TestTheAuditTrailStillTakesWhatWasTyped(t *testing.T) {
	w, r := httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader("{\"planId\":\"a\xff\",\"planId\":\"b\"}"))
	var v anOrder
	if !DecodeJSONAnyText(w, r, &v) || v.Plan != "b" {
		t.Error(w.Code, w.Body, v.Plan)
	}
}
