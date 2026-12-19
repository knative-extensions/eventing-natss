/*
Copyright 2026 The Knative Authors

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

package nats

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/test"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"knative.dev/pkg/injection"

	commonconfig "knative.dev/eventing-natss/pkg/common/config"
)

func testCertificate(t *testing.T) (certificatePEM, privateKeyPEM []byte) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "nats-client"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		IsCA:         true,
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificatePEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	privateKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)})
	return certificatePEM, privateKeyPEM
}

func TestBuildAuthOptionsFromCredentialAndMTLSSecrets(t *testing.T) {
	certificatePEM, privateKeyPEM := testCertificate(t)
	userKey, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	userSeed, err := userKey.Seed()
	if err != nil {
		t.Fatal(err)
	}
	credentialFile := []byte(fmt.Sprintf(`-----BEGIN NATS USER JWT-----
test.jwt.value
------END NATS USER JWT------

-----BEGIN USER NKEY SEED-----
%s
------END USER NKEY SEED------
`, userSeed))
	client := kubefake.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "knative-eventing"},
			Data:       map[string][]byte{"custom.creds": credentialFile},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "client-tls", Namespace: "knative-eventing"},
			Type:       corev1.SecretTypeTLS,
			Data: map[string][]byte{
				corev1.TLSCertKey:       certificatePEM,
				corev1.TLSPrivateKeyKey: privateKeyPEM,
				TLSCaCertKey:            certificatePEM,
			},
		},
	)
	secrets := client.CoreV1().Secrets("knative-eventing")
	options, err := buildAuthOption(context.Background(), commonconfig.ENConfigAuth{
		CredentialFile: &commonconfig.ENConfigAuthCredentialFile{Secret: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "credentials"},
			Key:                  "custom.creds",
		}},
		TLS: &commonconfig.ENConfigAuthTLS{Secret: &corev1.LocalObjectReference{Name: "client-tls"}},
	}, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if len(options) != 2 {
		t.Fatalf("auth option count = %d, want 2", len(options))
	}
	natsOptions := natsgo.GetDefaultOptions()
	for index, option := range options {
		if err := option(&natsOptions); err != nil {
			t.Fatalf("auth option %d: %v", index, err)
		}
	}
	if natsOptions.UserJWT == nil || natsOptions.SignatureCB == nil {
		t.Error("credential file did not configure UserJWT and signature callbacks")
	}
	jwt, err := natsOptions.UserJWT()
	if err != nil || jwt != "test.jwt.value" {
		t.Errorf("UserJWT() = %q, %v, want test JWT", jwt, err)
	}
	if signature, err := natsOptions.SignatureCB([]byte("nonce")); err != nil || len(signature) == 0 {
		t.Errorf("SignatureCB() returned %d bytes, %v", len(signature), err)
	}
	if !natsOptions.Secure {
		t.Error("client certificate must require TLS even for a nats:// URL")
	}
	if natsOptions.TLSConfig == nil || len(natsOptions.TLSConfig.Certificates) != 1 {
		t.Fatalf("mTLS client certificates = %#v, want one", natsOptions.TLSConfig)
	}
	if natsOptions.TLSConfig.MinVersion != 0 && natsOptions.TLSConfig.MinVersion < tls.VersionTLS12 {
		t.Errorf("TLS minimum version = %#x, want TLS 1.2 or newer", natsOptions.TLSConfig.MinVersion)
	}
	if natsOptions.TLSConfig.RootCAs == nil {
		t.Error("CA bundled with mTLS secret was not installed")
	}
}

func TestBuildRootCAOptionFromSecretAndBundle(t *testing.T) {
	certificatePEM, _ := testCertificate(t)
	client := kubefake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "root-ca", Namespace: "knative-eventing"},
		Data:       map[string][]byte{TLSCaCertKey: certificatePEM},
	})

	tests := []struct {
		name   string
		config commonconfig.ENConfigRootCA
	}{
		{
			name: "secret",
			config: commonconfig.ENConfigRootCA{Secret: &corev1.LocalObjectReference{
				Name: "root-ca",
			}},
		},
		{
			name:   "CA bundle",
			config: commonconfig.ENConfigRootCA{CABundle: base64.StdEncoding.EncodeToString(certificatePEM)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			option, err := buildRootCAOption(context.Background(), test.config, client.CoreV1().Secrets("knative-eventing"))
			if err != nil {
				t.Fatal(err)
			}
			natsOptions := natsgo.GetDefaultOptions()
			if err := option(&natsOptions); err != nil {
				t.Fatal(err)
			}
			if !natsOptions.Secure {
				t.Error("custom CA must require TLS even for a nats:// URL")
			}
			if natsOptions.TLSConfig == nil || natsOptions.TLSConfig.RootCAs == nil {
				t.Fatal("root CA option did not configure a certificate pool")
			}
		})
	}
}

func TestSecureOptionErrorsPreserveCategory(t *testing.T) {
	secrets := kubefake.NewSimpleClientset().CoreV1().Secrets("knative-eventing")
	_, err := buildAuthOption(context.Background(), commonconfig.ENConfigAuth{
		CredentialFile: &commonconfig.ENConfigAuthCredentialFile{Secret: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "missing"},
		}},
	}, secrets)
	if err == nil || !errors.Is(err, ErrBadCredentialFileOption) {
		t.Errorf("credential error = %v, want category %v", err, ErrBadCredentialFileOption)
	}
	_, err = buildAuthOption(context.Background(), commonconfig.ENConfigAuth{
		TLS: &commonconfig.ENConfigAuthTLS{Secret: &corev1.LocalObjectReference{Name: "missing"}},
	}, secrets)
	if err == nil || !errors.Is(err, ErrBadMTLSOption) {
		t.Errorf("mTLS error = %v, want category %v", err, ErrBadMTLSOption)
	}
}

func TestConnectionOptionsSurviveFilterSnapshot(t *testing.T) {
	server := natsserver.RunRandClientPortServer()
	defer server.Shutdown()
	for _, tc := range []struct {
		name                    string
		settings                string
		retry                   bool
		maxReconnects           int
		wait, jitter, jitterTLS time.Duration
	}{
		{
			name:          "retry initial connection with NATS defaults",
			settings:      "retryOnFailedConnect: true",
			retry:         true,
			maxReconnects: natsgo.DefaultMaxReconnect,
			wait:          natsgo.DefaultReconnectWait,
			jitter:        natsgo.DefaultReconnectJitter,
			jitterTLS:     natsgo.DefaultReconnectJitterTLS,
		},
		{
			name:          "unlimited reconnects without retrying the initial connection",
			settings:      "maxReconnects: -1, reconnectWaitMilliseconds: 250, reconnectJitterMilliseconds: 75, reconnectJitterTLSMilliseconds: 125",
			maxReconnects: -1,
			wait:          250 * time.Millisecond,
			jitter:        75 * time.Millisecond,
			jitterTLS:     125 * time.Millisecond,
		},
		{
			name:     "explicit zeros",
			settings: "maxReconnects: 0, reconnectWaitMilliseconds: 0, reconnectJitterMilliseconds: 0, reconnectJitterTLSMilliseconds: 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, err := ParseEventingNatsConfig(fmt.Sprintf("url: %s\nconnOpts: {%s}", server.ClientURL(), tc.settings))
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			filterConfig, err := ParseEventingNatsConfig(string(snapshot))
			if err != nil {
				t.Fatal(err)
			}
			conn, err := NewNatsConnWithSecrets(context.Background(), filterConfig, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			opts := conn.Opts
			if opts.RetryOnFailedConnect != tc.retry || opts.MaxReconnect != tc.maxReconnects || opts.ReconnectWait != tc.wait {
				t.Errorf("retry, max reconnects, wait = %t, %d, %s; want %t, %d, %s", opts.RetryOnFailedConnect, opts.MaxReconnect, opts.ReconnectWait, tc.retry, tc.maxReconnects, tc.wait)
			}
			if opts.CustomReconnectDelayCB != nil || opts.ReconnectJitter != tc.jitter || opts.ReconnectJitterTLS != tc.jitterTLS {
				t.Errorf("custom delay, jitter, TLS jitter = %t, %s, %s; want false, %s, %s", opts.CustomReconnectDelayCB != nil, opts.ReconnectJitter, opts.ReconnectJitterTLS, tc.jitter, tc.jitterTLS)
			}
		})
	}
}

func TestNewNatsConnWithSecretsUsesSuppliedSecretNamespace(t *testing.T) {
	client := kubefake.NewSimpleClientset()
	config := commonconfig.EventingNatsConfig{Auth: &commonconfig.ENConfigAuth{
		CredentialFile: &commonconfig.ENConfigAuthCredentialFile{Secret: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "credentials"},
		}},
	}}

	_, err := NewNatsConnWithSecrets(context.Background(), config,
		client.CoreV1().Secrets("knative-eventing"))
	if err == nil || !errors.Is(err, ErrBadCredentialFileOption) {
		t.Fatalf("NewNatsConnWithSecrets() error = %v, want category %v", err, ErrBadCredentialFileOption)
	}

	var secretGets []clienttesting.GetAction
	for _, action := range client.Actions() {
		if action.Matches("get", "secrets") {
			secretGets = append(secretGets, action.(clienttesting.GetAction))
		}
	}
	if len(secretGets) != 1 {
		t.Fatalf("Secret get actions = %#v, want exactly one", secretGets)
	}
	if got, want := secretGets[0].GetNamespace(), "knative-eventing"; got != want {
		t.Errorf("Secret namespace = %q, want %q", got, want)
	}
	if got, want := secretGets[0].GetName(), "credentials"; got != want {
		t.Errorf("Secret name = %q, want %q", got, want)
	}
}

func TestCompatibilityNamespaceSelection(t *testing.T) {
	t.Setenv("SYSTEM_NAMESPACE", "knative-eventing")
	if got, want := getNamespace(context.Background()), "knative-eventing"; got != want {
		t.Errorf("unscoped namespace = %q, want %q", got, want)
	}

	ctx := injection.WithNamespaceScope(context.Background(), "tenant")
	if got, want := getNamespace(ctx), "tenant"; got != want {
		t.Errorf("scoped namespace = %q, want %q", got, want)
	}
}
