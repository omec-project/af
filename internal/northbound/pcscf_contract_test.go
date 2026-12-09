// Copyright (C) 2026 Intel Corporation
//
// SPDX-License-Identifier: Apache-2.0

package northbound

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	afContext "github.com/omec-project/af/internal/context"
	"github.com/omec-project/openapi/v2/models"
)

// What the AF receives in an IMS deployment is built by the P-CSCF, in the kamailio route files of the
// ims-helm-charts chart (ims/files/pcscf/route/mo.cfg and mt.cfg). These tests send the same requests,
// byte for byte, in the order the P-CSCF sends them:
//
//   - the caller's leg (mo.cfg) asks for QoS when the INVITE carries SDP, and ends the session with
//     deletePDU when the call ends or fails (route N5_MOC_TERM);
//   - the callee's leg (mt.cfg) asks for QoS on every 180, 183 or 200 answer that carries SDP, so the
//     same media can be requested more than once during a call, and ends it with deletePDU (N5_MTC_TERM);
//   - every value is a string, the UE address is the source address of the SIP message ($si), the MSISDN
//     is the user part of the SIP URI ($fU for the caller, $tU for the callee), and no RTCP port is sent.
//
// The P-CSCF does not call patchPDU: the N5_PATCH_REQ routes are commented out.

const (
	pathCreatePDUVideo = "/api/nf/createPDUVideo"
	pathDeletePDU      = "/api/nf/deletePDU"
	pathPatchPDU       = "/api/nf/patchPDU"

	callerIp, callerMsisdn = "10.45.0.2", "9000000001"
	calleeIp, calleeMsisdn = "10.45.0.3", "9000000002"
)

// pcscfAudioBody is $var(body) of the audio branch.
func pcscfAudioBody(ueIp, audioPort, msisdn string) string {
	return `{"fromUEIP":"` + ueIp + `","fromUEAUDIOPORT":"` + audioPort + `","fromUEMSISDN":"` + msisdn + `"}`
}

// pcscfVideoBody is $var(body) of the video branch.
func pcscfVideoBody(ueIp, audioPort, videoPort, msisdn string) string {
	return `{"fromUEIP":"` + ueIp + `","fromUEAUDIOPORT":"` + audioPort + `","fromUEVIDEOPORT":"` + videoPort + `","fromUEMSISDN":"` + msisdn + `"}`
}

// pcscfDeleteBody is $var(body) of N5_MOC_TERM and N5_MTC_TERM.
func pcscfDeleteBody(msisdn string) string {
	return `{"fromUEMSISDN":"` + msisdn + `"}`
}

func TestPcscfMobileOriginatedAudioCall(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)

	// INVITE with an audio offer
	if rec := post(engine, pathCreatePDUAudio, pcscfAudioBody(callerIp, "49170", callerMsisdn)); rec.Code != http.StatusCreated {
		t.Fatalf("create audio: status %d body %s", rec.Code, rec.Body)
	}
	if got := len(pcf.created); got != 1 {
		t.Fatalf("PCF got %d app sessions, want 1", got)
	}
	req := pcf.created[0].AscReqData.Get()
	if req.GetGpsi() != "msisdn-"+callerMsisdn || req.GetUeIpv4() != callerIp {
		t.Errorf("the session is not for the caller: gpsi=%s ue=%s", req.GetGpsi(), req.GetUeIpv4())
	}

	// BYE, CANCEL or an error response
	if rec := post(engine, pathDeletePDU, pcscfDeleteBody(callerMsisdn)); rec.Code != http.StatusOK {
		t.Fatalf("delete: status %d body %s", rec.Code, rec.Body)
	}
	if len(pcf.deletes) != 1 || len(afContext.AF_Self().SessionsOf(callerMsisdn)) != 0 {
		t.Errorf("PCF deletes=%v, AF sessions left=%d", pcf.deletes, len(afContext.AF_Self().SessionsOf(callerMsisdn)))
	}
}

func TestPcscfMobileOriginatedVideoCall(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)

	if rec := post(engine, pathCreatePDUVideo, pcscfVideoBody(callerIp, "49170", "49180", callerMsisdn)); rec.Code != http.StatusCreated {
		t.Fatalf("create video: status %d body %s", rec.Code, rec.Body)
	}
	if n := len(pcf.created[0].AscReqData.Get().GetMedComponents()); n != 2 {
		t.Errorf("a video call carries audio and video, got %d media components", n)
	}
	if rec := post(engine, pathDeletePDU, pcscfDeleteBody(callerMsisdn)); rec.Code != http.StatusOK {
		t.Fatalf("delete: status %d body %s", rec.Code, rec.Body)
	}
	if len(pcf.deletes) != 1 {
		t.Errorf("PCF deletes = %v", pcf.deletes)
	}
}

// The callee's leg of a video call: the same request as the caller's, for the callee's address and number, and
// the media on the ports the callee's SDP names.
func TestPcscfMobileTerminatedVideoCall(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)
	for _, s := range afContext.AF_Self().SessionsOf(calleeMsisdn) {
		afContext.AF_Self().RemoveSession(s.Msisdn, s.CallbackId)
	}

	if rec := post(engine, pathCreatePDUVideo, pcscfVideoBody(calleeIp, "49172", "49182", calleeMsisdn)); rec.Code != http.StatusCreated {
		t.Fatalf("create video: status %d body %s", rec.Code, rec.Body)
	}
	req := pcf.created[0].AscReqData.Get()
	if req.GetGpsi() != "msisdn-"+calleeMsisdn || req.GetUeIpv4() != calleeIp {
		t.Errorf("the session is not for the callee: gpsi=%s ue=%s", req.GetGpsi(), req.GetUeIpv4())
	}
	var flows []string
	for _, c := range req.GetMedComponents() {
		for _, sub := range c.GetMedSubComps() {
			flows = append(flows, sub.FDescs...)
		}
	}
	for _, port := range []string{"49172", "49173", "49182", "49183"} {
		if !slices.Contains(flows, "permit out 17 from any to "+calleeIp+" "+port) {
			t.Errorf("no flow to the callee's port %s: %v", port, flows)
		}
	}

	if rec := post(engine, pathDeletePDU, pcscfDeleteBody(calleeMsisdn)); rec.Code != http.StatusOK {
		t.Fatalf("delete: status %d body %s", rec.Code, rec.Body)
	}
	if len(pcf.deletes) != 1 || len(afContext.AF_Self().SessionsOf(calleeMsisdn)) != 0 {
		t.Errorf("PCF deletes=%v, AF sessions left=%d", pcf.deletes, len(afContext.AF_Self().SessionsOf(calleeMsisdn)))
	}
}

// The callee's leg asks on the 183 and again on the 200, with the same media: both have to be accepted,
// and one deletePDU has to remove both sessions, or the second one would stay at the PCF for good.
func TestPcscfMobileTerminatedCallAsksOnEveryAnswer(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)

	for _, answer := range []string{"183 Session Progress", "200 OK"} {
		if rec := post(engine, pathCreatePDUAudio, pcscfAudioBody(calleeIp, "49172", calleeMsisdn)); rec.Code != http.StatusCreated {
			t.Fatalf("create audio on %s: status %d body %s", answer, rec.Code, rec.Body)
		}
	}
	if got := len(pcf.created); got != 2 {
		t.Fatalf("PCF got %d app sessions, want one per answer", got)
	}
	if got := len(afContext.AF_Self().SessionsOf(calleeMsisdn)); got != 2 {
		t.Fatalf("AF tracks %d sessions, want 2", got)
	}

	if rec := post(engine, pathDeletePDU, pcscfDeleteBody(calleeMsisdn)); rec.Code != http.StatusOK {
		t.Fatalf("delete: status %d body %s", rec.Code, rec.Body)
	}
	if len(pcf.deletes) != 2 || len(afContext.AF_Self().SessionsOf(calleeMsisdn)) != 0 {
		t.Errorf("PCF deletes=%v, AF sessions left=%d: every session of the call has to go", pcf.deletes, len(afContext.AF_Self().SessionsOf(calleeMsisdn)))
	}
}

// Both parties of a call have a session, and ending one party's leg leaves the other's alone.
func TestPcscfTwoPartyCallKeepsTheLegsApart(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)
	// the setup only clears the number it knows
	for _, s := range afContext.AF_Self().SessionsOf(calleeMsisdn) {
		afContext.AF_Self().RemoveSession(s.Msisdn, s.CallbackId)
	}

	if rec := post(engine, pathCreatePDUAudio, pcscfAudioBody(callerIp, "49170", callerMsisdn)); rec.Code != http.StatusCreated {
		t.Fatalf("caller: status %d body %s", rec.Code, rec.Body)
	}
	if rec := post(engine, pathCreatePDUAudio, pcscfAudioBody(calleeIp, "49172", calleeMsisdn)); rec.Code != http.StatusCreated {
		t.Fatalf("callee: status %d body %s", rec.Code, rec.Body)
	}
	if a, b := pcf.created[0].AscReqData.Get(), pcf.created[1].AscReqData.Get(); a.GetUeIpv4() == b.GetUeIpv4() || a.GetGpsi() == b.GetGpsi() {
		t.Fatalf("the two legs were not kept apart: %s/%s and %s/%s", a.GetGpsi(), a.GetUeIpv4(), b.GetGpsi(), b.GetUeIpv4())
	}

	if rec := post(engine, pathDeletePDU, pcscfDeleteBody(callerMsisdn)); rec.Code != http.StatusOK {
		t.Fatalf("end of the caller's leg: status %d body %s", rec.Code, rec.Body)
	}
	if got := len(afContext.AF_Self().SessionsOf(calleeMsisdn)); got != 1 {
		t.Errorf("the callee's session was removed with the caller's: %d left", got)
	}
	if rec := post(engine, pathDeletePDU, pcscfDeleteBody(calleeMsisdn)); rec.Code != http.StatusOK {
		t.Fatalf("end of the callee's leg: status %d body %s", rec.Code, rec.Body)
	}
	if len(pcf.deletes) != 2 {
		t.Errorf("PCF deletes = %v, want both sessions", pcf.deletes)
	}
}

// The P-CSCF resets its variables before reading the SDP, so a video call whose SDP has no audio line is
// sent with an empty audio port. The AF takes that as "no audio" and asks only for the video.
func TestPcscfVideoCallWithoutAnAudioLine(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)

	rec := post(engine, pathCreatePDUVideo, pcscfVideoBody(callerIp, "", "49180", callerMsisdn))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	comps := pcf.created[0].AscReqData.Get().GetMedComponents()
	if len(comps) != 1 {
		t.Fatalf("a call without an audio line must not ask for audio, got %d components", len(comps))
	}
	for _, c := range comps {
		if c.GetMedType() != models.MEDIATYPE_VIDEO {
			t.Errorf("media type %v, want VIDEO", c.GetMedType())
		}
	}
}

// MSISDNs of the deployment (msisdnStart in the values of ims-helm-charts) are plain digits.
func TestPcscfMsisdnsOfTheDeploymentAreAccepted(t *testing.T) {
	pcf := newFakePcf(t)
	engine := setup(t, pcf.URL)
	for _, msisdn := range []string{"9000000000", "9000000399", "55510"} {
		for _, s := range afContext.AF_Self().SessionsOf(msisdn) {
			afContext.AF_Self().RemoveSession(s.Msisdn, s.CallbackId)
		}
		if rec := post(engine, pathCreatePDUAudio, pcscfAudioBody(callerIp, "49170", msisdn)); rec.Code != http.StatusCreated {
			t.Errorf("MSISDN %s: status %d body %s", msisdn, rec.Code, rec.Body)
		}
		if rec := post(engine, pathDeletePDU, pcscfDeleteBody(msisdn)); rec.Code != http.StatusOK {
			t.Errorf("MSISDN %s: delete status %d body %s", msisdn, rec.Code, rec.Body)
		}
	}
}

// The PCF's tests replay these requests through the PCF (pcf/policyauthorization/af_ims_contract_test.go),
// from copies of the files below. They are what the AF sends for the requests above, so that the AF
// cannot change them without the PCF's copy being refreshed. Regenerate them with
//
//	go test ./internal/northbound -run TestPcfContractFixtures -update
//
// and copy the files to pcf/policyauthorization/testdata/af.
var updateFixtures = flag.Bool("update", false, "rewrite the fixtures in testdata/pcf-contract")

func TestPcfContractFixtures(t *testing.T) {
	type request struct{ path, body string }
	cases := []struct {
		file string
		// the requests the AF gets, and the number of the one whose request to the PCF is the fixture
		steps   []request
		fixture int
	}{
		{"create_audio_call.json", []request{{pathCreatePDUAudio, pcscfAudioBody(callerIp, "49170", callerMsisdn)}}, 0},
		{"create_video_call.json", []request{{pathCreatePDUVideo, pcscfVideoBody(callerIp, "49170", "49180", callerMsisdn)}}, 0},
		// the AF's own routes, which the P-CSCF of the ims-helm-charts deployment does not call
		{"patch_video_port_change.json", []request{
			{pathCreatePDUVideo, pcscfVideoBody(callerIp, "49170", "49180", callerMsisdn)},
			{pathPatchPDU, pcscfVideoBody(callerIp, "49170", "49190", callerMsisdn)},
		}, 1},
		{"patch_drop_video.json", []request{
			{pathCreatePDUVideo, pcscfVideoBody(callerIp, "49170", "49180", callerMsisdn)},
			{pathPatchPDU, pcscfAudioBody(callerIp, "49170", callerMsisdn)},
		}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			pcf := newFakePcf(t)
			engine := setup(t, pcf.URL)
			for _, step := range tc.steps {
				if rec := post(engine, step.path, step.body); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
					t.Fatalf("%s: status %d body %s", step.path, rec.Code, rec.Body)
				}
			}
			// the session id in the URIs is random
			masked := sessionIdInUri.ReplaceAllString(pcf.raw[tc.fixture], "/app-sessions/SESSION-ID")
			var doc any
			if err := json.Unmarshal([]byte(masked), &doc); err != nil {
				t.Fatal(err)
			}
			got, err := json.MarshalIndent(doc, "", "  ") // map keys come out sorted
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')

			path := filepath.Join("testdata", "pcf-contract", tc.file)
			if *updateFixtures {
				if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (create it with -update)", err)
			}
			if !bytes.Equal(want, got) {
				t.Errorf("the AF's request changed. If that is intended, refresh the fixture with -update and copy it to the PCF's tests.\nwant:\n%s\ngot:\n%s", want, got)
			}
		})
	}
}
