package otelx

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	logsdk "go.opentelemetry.io/otel/sdk/log"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

type tlsReceiver struct {
	collectorlogs.UnimplementedLogsServiceServer
}

func (*tlsReceiver) Export(context.Context, *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	return &collectorlogs.ExportLogsServiceResponse{}, nil
}

func TestTLSAndMutualTLS(t *testing.T) {
	dir := t.TempDir()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	caFile := write("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	issue := func(name string, serial int64, usage x509.ExtKeyUsage) (tls.Certificate, string, string) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
		der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		return pair, write(name+".pem", certPEM), write(name+".key", keyPEM)
	}
	serverCert, _, _ := issue("server", 2, x509.ExtKeyUsageServerAuth)
	_, clientCert, clientKey := issue("client", 3, x509.ExtKeyUsageClientAuth)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	for _, protocol := range []string{"http", "grpc"} {
		for _, mutual := range []bool{false, true} {
			t.Run(protocol+"/mutual="+map[bool]string{false: "false", true: "true"}[mutual], func(t *testing.T) {
				tc := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{serverCert}}
				if mutual {
					tc.ClientAuth, tc.ClientCAs = tls.RequireAndVerifyClientCert, pool
				}
				var endpoint string
				if protocol == "http" {
					s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/x-protobuf")
					}))
					s.TLS = tc
					s.StartTLS()
					defer s.Close()
					endpoint = s.URL
				} else {
					listener, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					s := grpc.NewServer(grpc.Creds(credentials.NewTLS(tc)))
					collectorlogs.RegisterLogsServiceServer(s, &tlsReceiver{})
					go func() { _ = s.Serve(listener) }()
					defer s.Stop()
					endpoint = "https://" + listener.Addr().String()
				}
				cfg := config.Config{Protocol: protocol, Endpoint: endpoint, CACertificate: caFile, Compression: "gzip",
					Delivery: config.Delivery{Mode: "memory"}}
				if mutual {
					cfg.ClientCertificate, cfg.ClientKey = clientCert, clientKey
				}
				for _, allowed := range []bool{true, false} {
					attempt := cfg
					if !allowed {
						if mutual {
							attempt.ClientCertificate, attempt.ClientKey = "", ""
						} else {
							attempt.CACertificate = "" // Private CA must not be trusted by default.
						}
					}
					exp, provider, err := SetupProvider(context.Background(), attempt)
					if err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					var record logsdk.Record
					record.SetBody(attribute.StringValue("secure wire body"))
					err = exp.Export(ctx, []logsdk.Record{record})
					cancel()
					_ = provider.Shutdown(context.Background())
					if (err == nil) != allowed {
						t.Fatalf("allowed=%v export=%v", allowed, err)
					}
				}
			})
		}
	}
	for _, cfg := range []config.Config{
		{Endpoint: "https://localhost", CACertificate: filepath.Join(dir, "missing.pem")},
		{Endpoint: "https://localhost", CACertificate: write("bad-ca.pem", []byte("not a certificate"))},
		{Endpoint: "https://localhost", ClientCertificate: clientCert, ClientKey: filepath.Join(dir, "missing.key")},
	} {
		if _, p, err := SetupProvider(context.Background(), cfg); err == nil {
			_ = p.Shutdown(context.Background())
			t.Fatal("invalid certificate did not fail startup")
		}
	}
}
