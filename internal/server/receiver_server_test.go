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
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/slok/go-http-metrics/middleware"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNewReceiverServer(t *testing.T) {
	kubeClient := fake.NewClientBuilder().Build()

	tests := []struct {
		name                  string
		noCrossNamespaceRefs  bool
		exportHTTPPathMetrics bool
		tlsConfig             *tls.Config
	}{
		{
			name: "default configuration",
		},
		{
			name:                  "restricted configuration with TLS",
			noCrossNamespaceRefs:  true,
			exportHTTPPathMetrics: true,
			tlsConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewReceiverServer(
				":9292",
				logr.Discard(),
				kubeClient,
				tt.noCrossNamespaceRefs,
				tt.exportHTTPPathMetrics,
				tt.tlsConfig,
			)

			if srv.port != ":9292" {
				t.Errorf("unexpected port: %s", srv.port)
			}
			if srv.kubeClient != kubeClient {
				t.Error("unexpected Kubernetes client")
			}
			if srv.noCrossNamespaceRefs != tt.noCrossNamespaceRefs {
				t.Error("unexpected cross-namespace configuration")
			}
			if srv.exportHTTPPathMetrics != tt.exportHTTPPathMetrics {
				t.Error("unexpected HTTP metrics configuration")
			}
			if srv.tlsConfig != tt.tlsConfig {
				t.Error("unexpected TLS configuration")
			}
		})
	}
}

func TestReceiverServerListenAndServe(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	kubeClient := fake.NewClientBuilder().Build()
	srv := NewReceiverServer(
		addr,
		logr.Discard(),
		kubeClient,
		false,
		false,
		nil,
	)

	stopCh := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		srv.ListenAndServe(stopCh, middleware.New(middleware.Config{}))
	}()

	t.Cleanup(func() {
		close(stopCh)
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			t.Error("receiver server did not shut down")
		}
	})

	httpClient := &http.Client{
		Timeout: time.Second,
	}
	defer httpClient.CloseIdleConnections()

	deadline := time.Now().Add(5 * time.Second)

	for {
		resp, err := httpClient.Get("http://" + addr + "/unknown")
		if err == nil {
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("expected status 404, got %d", resp.StatusCode)
			}
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("receiver server did not start: %v", err)
		}

		time.Sleep(50 * time.Millisecond)
	}
}

func TestReceiverServerListenAndServeTLS(t *testing.T) {
	// Obtain a TLS certificate and a trusted HTTP client.
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	tlsConfig := fixture.TLS.Clone()
	httpClient := fixture.Client()
	httpClient.Timeout = time.Second
	fixture.Close()
	defer httpClient.CloseIdleConnections()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	srv := NewReceiverServer(
		addr,
		logr.Discard(),
		fake.NewClientBuilder().Build(),
		false,
		true,
		tlsConfig,
	)

	stopCh := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		srv.ListenAndServe(
			stopCh,
			middleware.New(middleware.Config{}),
		)
	}()

	t.Cleanup(func() {
		close(stopCh)
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			t.Error("TLS receiver server did not shut down")
		}
	})

	deadline := time.Now().Add(5 * time.Second)

	for {
		resp, err := httpClient.Get("https://" + addr + "/unknown")
		if err == nil {
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("expected status 404, got %d", resp.StatusCode)
			}
			if resp.TLS == nil {
				t.Fatal("expected a TLS connection")
			}
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("TLS receiver server did not start: %v", err)
		}

		time.Sleep(50 * time.Millisecond)
	}
}
