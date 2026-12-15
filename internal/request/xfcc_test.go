// Copyright 2020-2025 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package request

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestHTTP_processXFCC(t *testing.T) {
	t.Parallel()

	ca := mustIssueTestCertificate(t, testCertificate{}, "client-ca", nil, func(c *x509.Certificate) {
		c.IsCA = true
		c.KeyUsage |= x509.KeyUsageCertSign
	})
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	validCert := mustIssueTestCertificate(t, ca, "alice", []string{"devs", "admins"}, nil)
	noUsername := mustIssueTestCertificate(t, ca, "", []string{"devs"}, nil)
	validEncodedCert := url.QueryEscape(validCert.pem)
	validHash := sha256Hex(validCert.cert.Raw)

	tests := []struct {
		name       string
		headerName string
		headerVals []string
		wantUser   string
		wantGroups []string
		wantErr    string
	}{
		{
			name:       "missing header",
			headerName: "X-Forwarded-Client-Cert",
			wantErr:    "no x-forwarded-client-cert header provided",
		},
		{
			name:       "multiple header values",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{"Cert=a", "Cert=b"},
			wantErr:    "multiple x-forwarded-client-cert headers are not allowed",
		},
		{
			name:       "multiple xfcc entries in one header",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Cert="` + validEncodedCert + `",Cert="` + validEncodedCert + `"`,
			},
			wantErr: "expected exactly one x-forwarded-client-cert entry",
		},
		{
			name:       "invalid xfcc header syntax",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Cert="abc`,
			},
			wantErr: "invalid x-forwarded-client-cert header",
		},
		{
			name:       "invalid field syntax",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Cert="` + validEncodedCert + `";BrokenField`,
			},
			wantErr: "invalid x-forwarded-client-cert fields",
		},
		{
			name:       "missing cert field",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Hash="` + validHash + `"`,
			},
			wantErr: "x-forwarded-client-cert missing Cert field",
		},
		{
			name:       "empty cert field",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Cert=""`,
			},
			wantErr: "x-forwarded-client-cert missing Cert field",
		},
		{
			name:       "invalid url escape in cert",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Hash=abc;Cert="%ZZ"`,
			},
			wantErr: "invalid forwarded client certificate",
		},
		{
			name:       "non pem cert",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Hash=abc;Cert="hello-world"`,
			},
			wantErr: "invalid forwarded client certificate: cert field is not valid PEM",
		},
		{
			name:       "hash mismatch",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Hash="deadbeef";Cert="` + validEncodedCert + `"`,
			},
			wantErr: "forwarded client certificate hash mismatch",
		},
		{
			name:       "certificate missing username",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Hash=` + sha256Hex(noUsername.cert.Raw) + `;Cert="` + url.QueryEscape(noUsername.pem) + `"`,
			},
			wantErr: "forwarded client certificate does not contain a username",
		},
		{
			name:       "reject cert without hash",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Cert="` + validEncodedCert + `"`,
			},
			wantErr: "x-forwarded-client-cert missing Hash field",
		},
		{
			name:       "valid cert with hash",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`Hash="` + strings.ToUpper(validHash) + `";Cert="` + validEncodedCert + `"`,
			},
			wantUser:   "alice",
			wantGroups: []string{"devs", "admins"},
		},
		{
			name:       "valid cert with extra spaces",
			headerName: "X-Forwarded-Client-Cert",
			headerVals: []string{
				`  Hash="` + validHash + `" ; Cert="` + validEncodedCert + `"  `,
			},
			wantUser:   "alice",
			wantGroups: []string{"devs", "admins"},
		},
		{
			name:       "custom header name",
			headerName: "X-Custom-XFCC",
			headerVals: []string{
				`Hash=` + validHash + `;Cert="` + validEncodedCert + `"`,
			},
			wantUser:   "alice",
			wantGroups: []string{"devs", "admins"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest("GET", "/", nil)
			for _, v := range tt.headerVals {
				req.Header.Add(tt.headerName, v)
			}

			h := http{
				Request:     req,
				xfcc_header: tt.headerName,
				clientCAs:   roots,
			}

			gotUser, gotGroups, err := h.processXFCC()
			if tt.wantErr != "" {
				if gotUser != "" || len(gotGroups) != 0 {
					t.Fatal("rejected certificate returned identity claims")
				}
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if gotUser != tt.wantUser {
				t.Fatalf("expected username %q, got %q", tt.wantUser, gotUser)
			}
			if !reflect.DeepEqual(gotGroups, tt.wantGroups) {
				t.Fatalf("expected groups %v, got %v", tt.wantGroups, gotGroups)
			}
		})
	}
}

func TestXFCCCertificateTrust(t *testing.T) {
	t.Parallel()

	ca := mustIssueTestCertificate(t, testCertificate{}, "client-ca", nil, func(c *x509.Certificate) {
		c.IsCA = true
		c.KeyUsage |= x509.KeyUsageCertSign
	})
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	valid := mustIssueTestCertificate(t, ca, "alice", []string{"tenant-a"}, nil)
	for _, tc := range []struct {
		name    string
		issuer  testCertificate
		modify  func(*x509.Certificate)
		roots   *x509.CertPool
		hash    string
		wantErr string
	}{
		{name: "trusted client", issuer: ca, roots: roots, hash: "valid"},
		{name: "missing hash", issuer: ca, roots: roots, wantErr: "missing Hash field"},
		{name: "empty hash", issuer: ca, roots: roots, hash: `""`, wantErr: "missing Hash field"},
		{name: "blank hash", issuer: ca, roots: roots, hash: `"   "`, wantErr: "missing Hash field"},
		{name: "malformed hash", issuer: ca, roots: roots, hash: "xyz", wantErr: "hash mismatch"},
		{name: "self-signed admin without hash", roots: roots, wantErr: "missing Hash field"},
		{name: "self-signed admin with matching hash", roots: roots, hash: "valid", wantErr: "cannot verify"},
		{name: "no configured CA", issuer: ca, hash: "valid", wantErr: "no trusted client certificate CA"},
		{name: "empty CA pool", issuer: ca, roots: x509.NewCertPool(), hash: "valid", wantErr: "cannot verify"},
		{name: "wrong CA", issuer: ca, roots: func() *x509.CertPool { p := x509.NewCertPool(); p.AddCert(valid.cert); return p }(), hash: "valid", wantErr: "cannot verify"},
		{name: "expired", issuer: ca, roots: roots, hash: "valid", modify: func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) }, wantErr: "expired"},
		{name: "not yet valid", issuer: ca, roots: roots, hash: "valid", modify: func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Minute) }, wantErr: "not yet valid"},
		{name: "server authentication only", issuer: ca, roots: roots, hash: "valid", modify: func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} }, wantErr: "incompatible key usage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cert := mustIssueTestCertificate(t, tc.issuer, "system:admin", []string{"system:masters"}, tc.modify)
			hash := tc.hash
			if hash == "valid" {
				hash = sha256Hex(cert.cert.Raw)
			}
			r := httptest.NewRequest("GET", "/api/v1/namespaces", nil)
			r.Header.Set("X-Forwarded-Client-Cert", `Cert="`+url.QueryEscape(cert.pem)+`"`)
			if hash != "" {
				r.Header.Set("X-Forwarded-Client-Cert", r.Header.Get("X-Forwarded-Client-Cert")+";Hash="+hash)
			}
			h := http{Request: r, xfcc_header: "X-Forwarded-Client-Cert", clientCAs: tc.roots}
			username, groups, err := h.processXFCC()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || username != "" || len(groups) != 0 {
					t.Fatalf("identity=%q/%v error=%v; want rejection containing %q", username, groups, err, tc.wantErr)
				}
				return
			}
			if err != nil || username != "system:admin" || !reflect.DeepEqual(groups, []string{"system:masters"}) {
				t.Fatalf("trusted identity=%q/%v error=%v", username, groups, err)
			}
		})
	}
}

type xfccTokenReviews struct {
	client.Writer
	calls int
}

func (w *xfccTokenReviews) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	w.calls++
	review := obj.(*authenticationv1.TokenReview)
	review.Status.Authenticated = true
	review.Status.User = authenticationv1.UserInfo{Username: "token-user", Groups: []string{"token-group"}}
	return nil
}

func TestXFCCProviderOrderingAndRequestIdentityReuse(t *testing.T) {
	t.Parallel()
	ca := mustIssueTestCertificate(t, testCertificate{}, "client-ca", nil, func(c *x509.Certificate) {
		c.IsCA = true
		c.KeyUsage |= x509.KeyUsageCertSign
	})
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	valid := mustIssueTestCertificate(t, ca, "alice", []string{"tenant-a"}, nil)
	for _, tc := range []struct {
		name    string
		types   []AuthType
		valid   bool
		want    string
		reviews int
	}{
		{"XFCC first", []AuthType{XForwardedClientCert, BearerToken}, true, "alice", 0},
		{"token first", []AuthType{BearerToken, XForwardedClientCert}, true, "token-user", 1},
		{"invalid XFCC falls back to token", []AuthType{XForwardedClientCert, BearerToken}, false, "token-user", 1},
		{"invalid XFCC alone rejects", []AuthType{XForwardedClientCert}, false, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/api/v1/namespaces", nil)
			header := `Cert="` + url.QueryEscape(valid.pem) + `"`
			if tc.valid {
				header += ";Hash=" + sha256Hex(valid.cert.Raw)
			}
			r.Header.Set("X-Forwarded-Client-Cert", header)
			r.Header.Set("Authorization", "Bearer valid-token")
			writer := &xfccTokenReviews{}
			resolved, username, _, err := ResolveUserAndGroups(r, tc.types, "", writer, nil, nil, false, "X-Forwarded-Client-Cert", roots)
			if username != tc.want || (err != nil) != (tc.want == "") || writer.calls != tc.reviews {
				t.Fatalf("identity=%q error=%v reviews=%d", username, err, writer.calls)
			}
			if err != nil {
				return
			}
			// A second resolver must reuse the validated identity, including XFCC,
			// without consulting providers or performing another review.
			_, cached, _, err := ResolveUserAndGroups(resolved, nil, "", nil, nil, nil, false, "", nil)
			if err != nil || cached != username || writer.calls != tc.reviews {
				t.Fatalf("cached identity=%q error=%v reviews=%d", cached, err, writer.calls)
			}
		})
	}
}

func TestCertIdentity(t *testing.T) {
	t.Parallel()

	cert := mustCreateTestCertificate(t, "bob", []string{"team-a", "team-b"}).cert

	user, groups := certIdentity(cert)
	if user != "bob" {
		t.Fatalf("expected username %q, got %q", "bob", user)
	}
	if !reflect.DeepEqual(groups, []string{"team-a", "team-b"}) {
		t.Fatalf("expected groups %v, got %v", []string{"team-a", "team-b"}, groups)
	}
}

func TestParseXFCCCert(t *testing.T) {
	t.Parallel()

	valid := mustCreateTestCertificate(t, "charlie", []string{"ops"})
	validEncoded := url.QueryEscape(valid.pem)

	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{
			name:  "valid pem",
			value: validEncoded,
		},
		{
			name:    "invalid url escape",
			value:   "%ZZ",
			wantErr: "cannot url-decode Cert field",
		},
		{
			name:    "not pem",
			value:   url.QueryEscape("not-a-pem"),
			wantErr: "cert field is not valid PEM",
		},
		{
			name:    "wrong pem block type",
			value:   url.QueryEscape(string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("abc")}))),
			wantErr: `unexpected PEM block type "RSA PRIVATE KEY"`,
		},
		{
			name:    "pem with trailing data",
			value:   url.QueryEscape(valid.pem + "\ntrailing"),
			wantErr: "cert field contains trailing unexpected data",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cert, err := parseXFCCCert(tt.value)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if cert.Subject.CommonName != "charlie" {
				t.Fatalf("expected CN %q, got %q", "charlie", cert.Subject.CommonName)
			}
		})
	}
}

func TestVerifyXFCCHash(t *testing.T) {
	t.Parallel()

	cert := mustCreateTestCertificate(t, "dora", []string{"qa"}).cert
	valid := sha256Hex(cert.Raw)

	tests := []struct {
		name    string
		hash    string
		wantErr string
	}{
		{
			name: "matching lowercase",
			hash: valid,
		},
		{
			name: "matching uppercase with spaces",
			hash: "  " + strings.ToUpper(valid) + "  ",
		},
		{
			name:    "mismatch",
			hash:    "deadbeef",
			wantErr: "expected",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := verifyXFCCHash(cert, tt.hash)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
		})
	}
}

func TestSplitXFCCEntries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		header  string
		want    []string
		wantErr string
	}{
		{
			name:   "single entry",
			header: `Hash="abc";Cert="def"`,
			want:   []string{`Hash="abc";Cert="def"`},
		},
		{
			name:   "two entries separated by comma",
			header: `Hash="abc";Cert="def",Hash="ghi";Cert="jkl"`,
			want:   []string{`Hash="abc";Cert="def"`, `Hash="ghi";Cert="jkl"`},
		},
		{
			name:   "comma inside quotes is preserved",
			header: `Subject="CN=alice,O=devs\,admins";Cert="def"`,
			want:   []string{`Subject="CN=alice,O=devs\,admins";Cert="def"`},
		},
		{
			name:    "unterminated quote",
			header:  `Subject="alice`,
			wantErr: "unterminated quote",
		},
		{
			name:    "dangling escape",
			header:  "\"abc\\",
			wantErr: "dangling escape",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := splitXFCCEntries(tt.header)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
}

func TestParseXFCCFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		entry   string
		want    map[string]string
		wantErr string
	}{
		{
			name:  "parses simple fields",
			entry: `Hash="abc";Cert="def"`,
			want: map[string]string{
				"Hash": "abc",
				"Cert": "def",
			},
		},
		{
			name:  "trims and skips empty parts",
			entry: ` ; Hash="abc" ; ; Cert="def" ; `,
			want: map[string]string{
				"Hash": "abc",
				"Cert": "def",
			},
		},
		{
			name:  "keeps unquoted value",
			entry: `Hash=abc;Cert=def`,
			want: map[string]string{
				"Hash": "abc",
				"Cert": "def",
			},
		},
		{
			name:  "quoted escaped value",
			entry: `Subject="CN=\"alice\"";Hash="abc"`,
			want: map[string]string{
				"Subject": `CN="alice"`,
				"Hash":    "abc",
			},
		},
		{
			name:    "missing equals",
			entry:   `Hash`,
			wantErr: "missing '=' in field",
		},
		{
			name:    "empty key",
			entry:   `=abc`,
			wantErr: "empty field name",
		},
		{
			name:    "invalid quoted value",
			entry:   `Subject="abc\`,
			wantErr: "invalid value for",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseXFCCFields(tt.entry)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
}

func TestSplitOutsideQuotes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		sep     rune
		want    []string
		wantErr string
	}{
		{
			name:  "splits on separator outside quotes",
			input: `a,"b,c",d`,
			sep:   ',',
			want:  []string{"a", `"b,c"`, "d"},
		},
		{
			name:  "keeps escaped quote content",
			input: `"a\"b",c`,
			sep:   ',',
			want:  []string{`"a\"b"`, "c"},
		},
		{
			name:    "unterminated quote",
			input:   `"abc`,
			sep:     ',',
			wantErr: "unterminated quote",
		},
		{
			name:    "dangling escape in quotes",
			input:   `"abc\`,
			sep:     ',',
			wantErr: "dangling escape",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := splitOutsideQuotes(tt.input, tt.sep)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
}

func TestUnquoteXFCCValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr string
	}{
		{
			name:  "quoted value",
			input: `"abc"`,
			want:  "abc",
		},
		{
			name:  "quoted escaped quote",
			input: `"a\"b"`,
			want:  `a"b`,
		},
		{
			name:  "unquoted value",
			input: `abc`,
			want:  "abc",
		},
		{
			name:    "dangling escape",
			input:   `"abc\` + `"`,
			wantErr: "dangling escape",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := unquoteXFCCValue(tt.input)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got != tt.want {
				t.Fatalf("expected %q, got %q", tt.want, got)
			}
		})
	}
}

func TestUnescapeQuoted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    string
		wantErr string
	}{
		{
			name:  "plain text",
			input: "abc",
			want:  "abc",
		},
		{
			name:  "escaped quote",
			input: `a\"b`,
			want:  `a"b`,
		},
		{
			name:  "escaped backslash",
			input: `a\\b`,
			want:  `a\b`,
		},
		{
			name:  "unknown escape is preserved as char",
			input: `a\qb`,
			want:  `aqb`,
		},
		{
			name:    "dangling escape",
			input:   `abc\`,
			wantErr: "dangling escape in quoted string",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := unescapeQuoted(tt.input)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
				return
			}

			if err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
			if got != tt.want {
				t.Fatalf("expected %q, got %q", tt.want, got)
			}
		})
	}
}

type testCertificate struct {
	cert *x509.Certificate
	pem  string
	key  crypto.Signer
}

func mustCreateTestCertificate(t testing.TB, commonName string, organizations []string) testCertificate {
	t.Helper()

	return mustIssueTestCertificate(t, testCertificate{}, commonName, organizations, nil)
}

func mustIssueTestCertificate(t testing.TB, issuer testCertificate, commonName string, organizations []string, modify func(*x509.Certificate)) testCertificate {
	t.Helper()

	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}

	template := &x509.Certificate{
		SerialNumber:          mustSerialNumber(t),
		Subject:               pkix.Name{CommonName: commonName, Organization: organizations},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	if modify != nil {
		modify(template)
	}

	parent, signingKey := issuer.cert, issuer.key
	if parent == nil {
		parent, signingKey = template, privateKey
	}

	der, err := x509.CreateCertificate(rand.Reader, template, parent, &privateKey.PublicKey, signingKey)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("failed to parse generated certificate: %v", err)
	}

	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: der,
	})

	return testCertificate{
		cert: cert,
		pem:  string(pemBytes),
		key:  privateKey,
	}
}

func mustSerialNumber(t testing.TB) *big.Int {
	t.Helper()

	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatalf("failed to generate serial number: %v", err)
	}

	return serial
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
