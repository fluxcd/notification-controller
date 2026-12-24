/*
Copyright 2026 The Flux authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/fluxcd/pkg/apis/meta"

	apiv1 "github.com/fluxcd/notification-controller/api/v1"
)

func FuzzReceiverServerNexusValidation(f *testing.F) {
	const token = "test-token"

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		f.Fatal(err)
	}

	secret := &corev1.Secret{
		Name:      "nexus-token",
		Namespace: "default",
		Data: map[string][]byte{
			"token": []byte(token),
		},
	}

	kubeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(secret).
		Build()

	server := &ReceiverServer{
		logger:     logr.Discard(),
		kubeClient: kubeClient,
	}

	receiver := apiv1.Receiver{
		Name:      "nexus-receiver",
		Namespace: "default",
		Spec: apiv1.ReceiverSpec{
			Type: apiv1.NexusReceiver,
			SecretRef: &meta.LocalObjectReference{
				Name: "nexus-token",
			},
		},
	}

	f.Add([]byte(`{"action":"UPDATED","repositoryName":"test"}`), "", true)
	f.Add([]byte(`{}`), "", true)
	f.Add([]byte(`{`), "", true)
	f.Add([]byte(`{"action":123}`), "", true)
	f.Add([]byte(`{"repositoryName":[]}`), "", true)
	f.Add([]byte{}, "", true)
	f.Add([]byte{0xff, 0x00}, "", true)
	f.Add([]byte(`{}`), "", false)
	f.Add([]byte(`{}`), "invalid-signature", false)

	f.Fuzz(func(t *testing.T, payload []byte, signature string, signPayload bool) {
		if len(payload) > 64*1024 || len(signature) > 4096 {
			t.Skip()
		}

		mac := hmac.New(sha1.New, []byte(token))
		_, _ = mac.Write(payload)
		expectedSignature := hex.EncodeToString(mac.Sum(nil))

		if signPayload {
			signature = expectedSignature
		}

		req := httptest.NewRequest(
			http.MethodPost,
			"/hook/test",
			bytes.NewReader(payload),
		)
		req.Header.Set("X-Nexus-Webhook-Signature", signature)

		result, err := server.validate(
			context.Background(),
			receiver,
			req,
		)

		var decoded struct {
			Action         string `json:"action"`
			RepositoryName string `json:"repositoryName"`
		}

		validPayload := json.Unmarshal(payload, &decoded) == nil
		validSignature := signature == expectedSignature

		if !validSignature || !validPayload {
			if err == nil {
				t.Fatal("expected invalid Nexus request to be rejected")
			}
			return
		}

		if err != nil {
			t.Fatalf("valid Nexus request rejected: %v", err)
		}

		if result == nil {
			t.Fatal("expected non-nil validation result")
		}

		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatalf("unable to read validated request body: %v", err)
		}

		if !bytes.Equal(body, payload) {
			t.Fatal("validated request body was not preserved")
		}
	})
}
