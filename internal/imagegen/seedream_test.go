package imagegen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestSeedreamCredentialFailureDoesNotSubmit(t *testing.T) {
	localFailure := &ProviderError{Code: ErrorAuthentication, CredentialReason: "authorization_required", KeychainStatus: -25308}
	client := NewSeedreamClient(func(context.Context) (string, error) { return "", localFailure })
	client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unavailable local credential reached the image provider")
		return nil, nil
	})
	_, err := client.Generate(context.Background(), Request{Prompt: "A studio lamp", Mode: ModeTextToImage})
	if err != localFailure || !strings.Contains(Diagnostic(err), "provider request not sent") {
		t.Fatal("local credential evidence was lost", err)
	}
}

func TestSeedreamProviderAuthenticationKeepsHTTPDiagnostic(t *testing.T) {
	client := NewSeedreamClient(func(context.Context) (string, error) { return "local-test-key", nil })
	calls := 0
	client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return providerHTTPResponse(http.StatusUnauthorized, []byte(`{"error":{"code":"AuthenticationError"}}`)), nil
	})
	_, err := client.Generate(context.Background(), Request{Prompt: "A studio lamp", Mode: ModeTextToImage})
	if calls != 1 || Diagnostic(err) != "Image generation: authentication_failed HTTP 401 AuthenticationError." {
		t.Fatalf("provider authentication diagnosis changed: calls=%d error=%s", calls, Diagnostic(err))
	}
}

func TestSeedreamSingleImage(t *testing.T) {
	raw := testPNG(t)
	ref := "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)
	for _, input := range []Request{{Prompt: "一盏台灯", Mode: ModeTextToImage}, {Prompt: "替换背景", Mode: ModeSubject, ReferenceDataURL: ref}} {
		client := NewSeedreamClient(func(context.Context) (string, error) { return "local-test-key", nil })
		const resultURL = "https://ark-content-generation-v2-cn-beijing.tos-cn-beijing.volces.com/example/image.png"
		calls := 0
		client.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				if r.Method != http.MethodPost || r.URL.String() != SeedreamEndpoint || r.Header.Get("Authorization") != "Bearer local-test-key" {
					t.Fatal("generation request")
				}
				var got map[string]any
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Fatal(err)
				}
				want := map[string]any{"model": "doubao-seedream-5-0-pro-260628", "prompt": input.Prompt, "size": "1.5K", "watermark": false}
				if input.Mode == ModeSubject {
					want["image"] = ref
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatal("unexpected image generation options")
				}
				return providerHTTPResponse(200, []byte(`{"model":"doubao-seedream-5-0-pro-260628","data":[{"url":"`+resultURL+`"}]}`)), nil
			}
			if r.Method != http.MethodGet || r.URL.String() != resultURL || r.Header.Get("Authorization") != "" {
				t.Fatal("unexpected image download")
			}
			return providerHTTPResponse(200, raw), nil
		})
		opened, confirmed := 0, 0
		input.Meter = &Meter{BeforeDispatch: func() error { opened++; return nil }, Generated: func(_ string, w, h int) {
			if w <= 0 || h <= 0 {
				t.Fatal("missing image dimensions")
			}
			confirmed++
		}, NoCharge: func() { t.Fatal("successful image treated as free") }}
		out, err := client.Generate(context.Background(), input)
		if opened != 1 || confirmed != 1 {
			t.Fatal("repeated or missing image receipt", opened, confirmed)
		}
		if err != nil || calls != 2 || out.MediaType != "image/png" || !bytes.Equal(out.Bytes, raw) {
			t.Fatalf("calls=%d result=%s err=%v", calls, out.MediaType, err)
		}
	}
}

func TestSeedreamRejectedRequestIsNotResubmitted(t *testing.T) {
	client := NewSeedreamClient(func(context.Context) (string, error) { return "local-test-key", nil })
	calls := 0
	client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return providerHTTPResponse(http.StatusTooManyRequests, nil), nil
	})
	_, err := client.Generate(context.Background(), Request{Prompt: "desk lamp", Mode: ModeTextToImage})
	if calls != 1 || ErrorCode(err) != ErrorRateLimited {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestSeedreamCredentialCancelDoesNotSubmit(t *testing.T) {
	client := NewSeedreamClient(func(context.Context) (string, error) {
		return "", &ProviderError{Code: ErrorRequestCanceled}
	})
	client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("credential cancellation reached provider transport")
		return nil, nil
	})
	_, err := client.Generate(context.Background(), Request{Mode: ModeTextToImage, Prompt: "studio lamp"})
	if ErrorCode(err) != ErrorRequestCanceled {
		t.Fatalf("cancel status = %v", err)
	}
}

func TestSeedreamReferenceBoundaryPrecedesCredential(t *testing.T) {
	client := NewSeedreamClient(func(context.Context) (string, error) {
		t.Fatal("invalid reference entered credential flow")
		return "", nil
	})
	for _, input := range []Request{
		{Mode: ModeSubject, Prompt: "change background"},
		{Mode: ModeSubject, Prompt: "change background", ReferenceDataURL: "previous-turn.png"},
		{Mode: ModeTextToImage, Prompt: "studio lamp", ReferenceDataURL: "data:image/png;base64,AA=="},
	} {
		if _, err := client.Generate(context.Background(), input); ErrorCode(err) != ErrorInvalidRequest {
			t.Fatalf("input accepted: %v", err)
		}
	}
}

func TestSeedreamReportedOutputWithoutDownloadLink(t *testing.T) {
	c := NewSeedreamClient(func(context.Context) (string, error) { return "example", nil })
	c.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			t.Fatal("unexpected download")
		}
		return providerHTTPResponse(200, []byte(`{"model":"doubao-seedream-5-0-pro-260628","usage":{"generated_images":1},"data":[{"size":"1536x1536"}]}`)), nil
	})
	count := 0
	_, err := c.Generate(context.Background(), Request{Mode: ModeTextToImage, Prompt: "A pencil", Meter: &Meter{BeforeDispatch: func() error { return nil }, Generated: func(_ string, w, h int) {
		if w == 1536 && h == 1536 {
			count++
		}
	}}})
	if err == nil || count != 1 {
		t.Fatal("output billing and delivery were conflated", count, err)
	}
}

func TestSeedreamSupplierConfirmedZeroOutputs(t *testing.T) {
	c := NewSeedreamClient(func(context.Context) (string, error) { return "example", nil })
	c.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return providerHTTPResponse(200, []byte(`{"model":"doubao-seedream-5-0-pro-260628","usage":{"generated_images":0},"data":[]}`)), nil
	})
	open, free := 0, 0
	_, err := c.Generate(context.Background(), Request{Mode: ModeTextToImage, Prompt: "a pencil", Meter: &Meter{
		BeforeDispatch: func() error { open++; return nil }, NoCharge: func() { free++ }, Generated: func(string, int, int) { t.Fatal("zero output priced as an image") }}})
	if err == nil || open != 1 || free != 1 {
		t.Fatalf("open=%d free=%d err=%v", open, free, err)
	}
}

func TestSeedreamDispatchedMissingGenerationFactsUsesRequestOnce(t *testing.T) {
	c := NewSeedreamClient(func(context.Context) (string, error) { return "fixture", nil })
	var calls, opened, sent, estimated int
	c.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return providerHTTPResponse(200, []byte(`{"model":"doubao-seedream-5-0-pro-260628","data":[]}`)), nil
	})
	_, err := c.Generate(context.Background(), Request{Mode: ModeTextToImage, Prompt: "a pencil", Meter: &Meter{
		BeforeDispatch: func() error { opened++; return nil }, Dispatched: func() { sent++ }, Estimate: func() { estimated++ },
		Generated: func(string, int, int) { t.Fatal("missing actual pixels") }, NoCharge: func() { t.Fatal("dispatched estimate incorrectly waived") },
	}})
	if err == nil || calls != 1 || opened != 1 || sent != 1 || estimated != 1 {
		t.Fatal(calls, opened, sent, estimated, err)
	}
}
