// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package northbound

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	afContext "github.com/omec-project/af/internal/context"
)

// The AF replaces the Java n5 proxy (aether-docker-components/ims/n5). The P-CSCF and the PCF were
// built against what that proxy sent, so the AF has to send the same thing unless there is a reason
// not to. These tests spell out, field by field, the request the AF must send for a call: what the
// n5 proxy sent, except where a comment marked "differs from n5" says why the AF does otherwise.
// Anything else that changes, a bandwidth, a flow description, a QoS reference, fails the test.

const (
	n5AfIp      = "127.0.0.201" // the AF's registerIPv4 in the test configuration
	n5AfPort    = "8000"
	n5UeIp      = "10.45.0.2"
	n5Msisdn    = "55510"
	n5AudioPort = 49170
	n5VideoPort = 49180
	// RTCP ports the SDP names with a=rtcp (RFC 3605). They are not the RTP port + 1, so that a test that
	// sends them can tell them from the defaults.
	n5AudioRtcpPort = 49175
	n5VideoRtcpPort = 49185
)

var sessionIdInUri = regexp.MustCompile(`/app-sessions/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// The values are float64 and []any because they are compared with a request decoded from JSON.

// n5Flow is a media sub component: one UDP flow to and from a port of the UE.
func n5Flow(fNum, port int, bandwidth, usage string) map[string]any {
	p := strconv.Itoa(port)
	return map[string]any{
		"fNum": float64(fNum),
		"fDescs": []any{
			"permit out 17 from any to " + n5UeIp + " " + p,
			"permit in 17 from " + n5UeIp + " " + p + " to any",
		},
		"fStatus":   "ENABLED",
		"marBwDl":   bandwidth,
		"marBwUl":   bandwidth,
		"flowUsage": usage,
	}
}

// n5Component is a media component with an RTP flow and, on the next fNum, its RTCP flow at 128 Kbps.
//
// Differs from n5: n5 keyed the components and sub components "0" and "1" and gave every component
// medCompN 1, so the PCF, which keys the rules of a session by "<medCompN>-<fNum>", could not tell the
// audio flows from the video ones. The AF numbers both from 1 and keys them by their number.
func n5Component(medCompN int, medType, qosReference string, rtpPort, rtcpPort int, rtpBandwidth string) map[string]any {
	return map[string]any{
		"medCompN":     float64(medCompN),
		"qosReference": qosReference,
		"medType":      medType,
		"codecs":       []any{"downlink\noffer\n", "uplink\nanswer\n"},
		"medSubComps": map[string]any{
			"1": n5Flow(1, rtpPort, rtpBandwidth, "NO_INFO"),
			"2": n5Flow(2, rtcpPort, "128 Kbps", "RTCP"),
		},
	}
}

// The RTCP port is the RTP port + 1 unless the P-CSCF names it (RFC 3550 clause 11), which is also what
// the n5 proxy did.

func n5AudioComponent(rtcpPort int) map[string]any {
	return n5Component(1, "AUDIO", "qosVoNR", n5AudioPort, rtcpPort, "128 Kbps")
}

func n5VideoComponent(rtcpPort int) map[string]any {
	return n5Component(2, "VIDEO", "qosViNR", n5VideoPort, rtcpPort, "2048 Kbps")
}

// n5Request is the app session the AF should create for a call with the given media components.
// The session id in the URIs is masked as <id>, see actualRequest.
func n5Request(components ...map[string]any) map[string]any {
	medComponents := map[string]any{}
	for i, c := range components {
		medComponents[strconv.Itoa(i+1)] = c
	}
	// Differs from n5: the notification URI is per session and is also the events subscription URI.
	// The PCF posts to <notifUri>/notify and <notifUri>/terminate, and the AF finds the session from the
	// id in the URI; n5 sent http://<AF IP>:<AF port> for every session and no evSubsc.notifUri.
	notifUri := "http://" + n5AfIp + ":" + n5AfPort + afContext.CallbackBasePath + "/<id>"
	return map[string]any{"ascReqData": map[string]any{
		"afAppId":       "+g.3gpp.icsi-ref=\"urn%3Aurn-7%3A3gpp-service.ims.icsi.mmtel\"",
		"dnn":           "ims",
		"medComponents": medComponents,
		"evSubsc": map[string]any{
			"events": []any{
				// Differs from n5: NotifMethod PERIODIC needs repPeriod, n5 left it out.
				map[string]any{"event": "QOS_NOTIF", "notifMethod": "PERIODIC", "repPeriod": float64(60)},
				map[string]any{"event": "ANI_REPORT", "notifMethod": "ONE_TIME"},
			},
			"notifUri": notifUri,
		},
		"notifUri": notifUri,
		// Differs from n5: no sponStatus. n5 sent SPONSOR_DISABLED, which is the default, and no
		// sponsor is named, so there is nothing to disable.
		"gpsi": "msisdn-" + n5Msisdn,
		// Differs from n5: the AF asks for the features its flows use; n5 sent "5".
		"suppFeat": "14034",
		"ueIpv4":   n5UeIp,
	}}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// actualRequest parses what the AF sent and masks the session id in the URIs.
func actualRequest(t *testing.T, raw string) map[string]any {
	t.Helper()
	masked := sessionIdInUri.ReplaceAllString(raw, "/app-sessions/<id>")
	var m map[string]any
	if err := json.Unmarshal([]byte(masked), &m); err != nil {
		t.Fatalf("the AF's request is not JSON: %v\n%s", err, raw)
	}
	return m
}

// diff reports the differences between two parsed documents as paths, or nil if they are equal.
func diff(path string, want, got any) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{path + ": want an object, got " + describe(got)}
		}
		var out []string
		for _, k := range sortedKeys(w) {
			if _, present := g[k]; !present {
				out = append(out, path+"."+k+": missing")
				continue
			}
			out = append(out, diff(path+"."+k, w[k], g[k])...)
		}
		for _, k := range sortedKeys(g) {
			if _, present := w[k]; !present {
				out = append(out, path+"."+k+": unexpected "+describe(g[k]))
			}
		}
		return out
	default:
		if !reflect.DeepEqual(want, got) {
			return []string{path + ": want " + describe(want) + ", got " + describe(got)}
		}
		return nil
	}
}

func describe(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func TestAudioCallMatchesN5(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)

	rec := post(engine, pathCreatePDUAudio, `{"fromUEIP":"`+n5UeIp+`","fromUEAUDIOPORT":"`+strconv.Itoa(n5AudioPort)+`","fromUEMSISDN":"`+n5Msisdn+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create audio: status %d body %s", rec.Code, rec.Body)
	}

	want := n5Request(n5AudioComponent(n5AudioPort + 1))
	if d := diff("$", want, actualRequest(t, pcf.raw[0])); len(d) != 0 {
		t.Errorf("the AF's audio request differs from what n5 sent beyond the listed differences:\n  %s", strings.Join(d, "\n  "))
	}
}

func TestVideoCallMatchesN5(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)

	rec := post(engine, "/api/nf/createPDUVideo", `{"fromUEIP":"`+n5UeIp+`","fromUEAUDIOPORT":"`+strconv.Itoa(n5AudioPort)+
		`","fromUEVIDEOPORT":"`+strconv.Itoa(n5VideoPort)+`","fromUEMSISDN":"`+n5Msisdn+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create video: status %d body %s", rec.Code, rec.Body)
	}

	want := n5Request(n5AudioComponent(n5AudioPort+1), n5VideoComponent(n5VideoPort+1))
	if d := diff("$", want, actualRequest(t, pcf.raw[0])); len(d) != 0 {
		t.Errorf("the AF's video request differs from what n5 sent beyond the listed differences:\n  %s", strings.Join(d, "\n  "))
	}
}

// Explicit RTCP ports, as the P-CSCF sends them when the SDP names them, end up in the RTCP flows instead of
// the RTP port + 1.
func TestExplicitRtcpPortsMatchN5(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)

	rec := post(engine, "/api/nf/createPDUVideo", `{"fromUEIP":"`+n5UeIp+`","fromUEAUDIOPORT":"`+strconv.Itoa(n5AudioPort)+
		`","fromUERTCPPORT":"`+strconv.Itoa(n5AudioRtcpPort)+`","fromUEVIDEOPORT":"`+strconv.Itoa(n5VideoPort)+
		`","fromUEVIDEORTCPPORT":"`+strconv.Itoa(n5VideoRtcpPort)+`","fromUEMSISDN":"`+n5Msisdn+`"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create video: status %d body %s", rec.Code, rec.Body)
	}
	want := n5Request(n5AudioComponent(n5AudioRtcpPort), n5VideoComponent(n5VideoRtcpPort))
	if d := diff("$", want, actualRequest(t, pcf.raw[0])); len(d) != 0 {
		t.Errorf("explicit RTCP ports:\n  %s", strings.Join(d, "\n  "))
	}
}

// The comparison must be able to fail, or the tests above prove nothing.
func TestN5ComparisonDetectsChanges(t *testing.T) {
	want := n5Request(n5AudioComponent(n5AudioPort + 1))
	cases := map[string]func(asc map[string]any){
		"QoS reference": func(asc map[string]any) {
			asc["medComponents"].(map[string]any)["1"].(map[string]any)["qosReference"] = "qosOther"
		},
		"bandwidth": func(asc map[string]any) {
			asc["medComponents"].(map[string]any)["1"].(map[string]any)["medSubComps"].(map[string]any)["1"].(map[string]any)["marBwDl"] = "64 Kbps"
		},
		"flow description": func(asc map[string]any) {
			subs := asc["medComponents"].(map[string]any)["1"].(map[string]any)["medSubComps"].(map[string]any)
			subs["1"].(map[string]any)["fDescs"] = []any{"permit out ip from any to any"}
		},
		"extra field":   func(asc map[string]any) { asc["extra"] = true },
		"missing field": func(asc map[string]any) { delete(asc, "gpsi") },
		"dnn":           func(asc map[string]any) { asc["dnn"] = "internet" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			got := n5Request(n5AudioComponent(n5AudioPort + 1)) // a fresh copy to mutate
			mutate(got["ascReqData"].(map[string]any))
			if d := diff("$", want, got); len(d) == 0 {
				t.Error("the comparison did not notice the change")
			}
		})
	}
	if d := diff("$", want, n5Request(n5AudioComponent(n5AudioPort+1))); len(d) != 0 {
		t.Errorf("identical documents compare as different: %v", d)
	}
}
