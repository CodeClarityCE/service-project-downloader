package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	codeclarity "github.com/CodeClarityCE/utility-types/codeclarity_db"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// Made-up keys, built at run time so the secret scan does not mistake them for real ones.
var (
	hexA = strings.Repeat("00112233445566778899aabbccddeeff", 2)
	hexB = strings.Repeat("ffeeddccbbaa99887766554433221100", 2)
)

// sealedIntegration is an integration whose token is sealed under hexA, which it also configures.
func sealedIntegration(t *testing.T, domain, token string) codeclarity.Integration {
	t.Helper()
	t.Setenv("SECRETS_ENCRYPTION_KEY", hexA)
	id := uuid.New()
	return codeclarity.Integration{
		Id:                   id,
		AccessTokenEncrypted: seal(t, token, "integration.access_token:"+id.String()),
		ServiceDomain:        domain,
	}
}

// seal encrypts under hexA like the API's SecretsCipher.
func seal(t *testing.T, plaintext, context string) codeclarity.EncryptedSecret {
	t.Helper()
	key, err := hex.DecodeString(hexA)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(key)
	return codeclarity.EncryptedSecret{
		KeyID:      hex.EncodeToString(sum[:8]),
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(gcm.Seal(nil, nonce, []byte(plaintext), []byte(context))),
	}
}

// Sealed by the API's cipher; the API's integration secrets test opens the same value.
func apiSealedIntegration() codeclarity.Integration {
	return codeclarity.Integration{
		Id: uuid.MustParse("6f1c0a52-3c1e-4c39-9a5b-0d6d2f0c7a11"),
		AccessTokenEncrypted: codeclarity.EncryptedSecret{
			KeyID:      "4773d12e2371bb93",
			Nonce:      "zNLbnMi2kQdAyAoT",
			Ciphertext: "6Tv1n8+pKZx2DhLPr0iHR8dRzz4Hj96pU/ArJbClcya5",
		},
	}
}

func TestAccessTokenOpensWhatTheAPISealed(t *testing.T) {
	t.Setenv("SECRETS_ENCRYPTION_KEY", hexA)
	got, err := accessToken(apiSealedIntegration())
	if err != nil || got != "sealed-by-the-api" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAccessTokenRefusesAValueOfAnotherRowOrField(t *testing.T) {
	t.Setenv("SECRETS_ENCRYPTION_KEY", hexA)
	otherRow := apiSealedIntegration()
	otherRow.Id = uuid.New()
	otherField := codeclarity.Integration{Id: uuid.New()}
	otherField.AccessTokenEncrypted = seal(t, "refresh", "integration.refresh_token:"+otherField.Id.String())
	for name, integration := range map[string]codeclarity.Integration{"row": otherRow, "field": otherField} {
		if got, err := accessToken(integration); !errors.Is(err, ErrTokenUnreadable) || got != "" {
			t.Errorf("another %s: got %q, %v", name, got, err)
		}
	}
}

func TestCloneWithoutTheRightKeyFailsClearlyBeforeGitRuns(t *testing.T) {
	t.Setenv("DOWNLOAD_PATH", t.TempDir())
	rec := recordGit(t, false)
	fakeDNS(t, map[string]string{"gitlab.example.com": "203.0.113.10"})
	logs := captureLogs(t)
	integration := sealedIntegration(t, "https://gitlab.example.com", testToken)

	for name, tc := range map[string]struct{ key, want string }{
		"missing":   {"", "SECRETS_ENCRYPTION_KEY is not set"},
		"malformed": {"abc", "must be 64 hex characters"},
		"another":   {hexB, "encrypted with another key"},
	} {
		t.Setenv("SECRETS_ENCRYPTION_KEY", tc.key)
		err := Git(headAnalysis(), vcsProject("https://gitlab.example.com/group/repo"), integration, uuid.New())
		if !errors.Is(err, ErrTokenUnreadable) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s key: got %v", name, err)
		}
		reason := downloadFailureReason(err)
		if !strings.Contains(reason, "could not be decrypted") {
			t.Errorf("%s key: unclear reason %q", name, reason)
		}
		for _, secret := range []string{testToken, integration.AccessTokenEncrypted.Ciphertext} {
			if strings.Contains(err.Error()+reason+logs.String(), secret) {
				t.Errorf("%s key: the error or log holds the token", name)
			}
		}
	}
	if calls := rec.all(); len(calls) != 0 {
		t.Errorf("want no git process, got %v", calls)
	}
}

func TestAnIntegrationWithoutASealedTokenFailsBeforeGitRuns(t *testing.T) {
	t.Setenv("DOWNLOAD_PATH", t.TempDir())
	t.Setenv("SECRETS_ENCRYPTION_KEY", hexA)
	rec := recordGit(t, false)
	fakeDNS(t, map[string]string{"gitlab.example.com": "203.0.113.10"})

	for _, column := range []string{`{}`, `null`, `{"other":1}`} {
		integration := codeclarity.Integration{Id: uuid.New(), ServiceDomain: "https://gitlab.example.com"}
		if err := json.Unmarshal([]byte(column), &integration.AccessTokenEncrypted); err != nil {
			t.Fatal(err)
		}
		err := Git(headAnalysis(), vcsProject("https://gitlab.example.com/group/repo"), integration, uuid.New())
		if !errors.Is(err, ErrTokenUnreadable) {
			t.Errorf("%s: want ErrTokenUnreadable, got %v", column, err)
		}
	}
	if calls := rec.all(); len(calls) != 0 {
		t.Errorf("want no git process, got %v", calls)
	}
}

func TestASealedEmptyTokenIsNoToken(t *testing.T) {
	got, err := accessToken(sealedIntegration(t, "https://gitlab.example.com", ""))
	if err != nil || got != "" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// integrationRow is a connection that answers every query with one integration row.
type integrationRow struct {
	recordingConn
	id string
}

func (c integrationRow) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (integrationRow) Driver() driver.Driver                          { return nil }
func (c integrationRow) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	*c.queries = append(*c.queries, query)
	return &oneRow{id: c.id}, nil
}

type oneRow struct {
	id   string
	done bool
}

func (*oneRow) Columns() []string { return []string{"id", "access_token_encrypted"} }
func (*oneRow) Close() error      { return nil }
func (r *oneRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.id
	dest[1] = []byte(`{"keyId": "k", "nonce": "n", "ciphertext": "c"}`)
	return nil
}

func TestGetIntegrationReadsTheEncryptedColumn(t *testing.T) {
	var queries []string
	id := uuid.New()
	db := bun.NewDB(sql.OpenDB(integrationRow{recordingConn{&queries}, id.String()}), pgdialect.New())
	defer db.Close()

	got, err := getIntegration(db, id)
	if err != nil {
		t.Fatal(err)
	}
	if want := (codeclarity.EncryptedSecret{KeyID: "k", Nonce: "n", Ciphertext: "c"}); got.AccessTokenEncrypted != want {
		t.Errorf("got %+v", got.AccessTokenEncrypted)
	}
	if len(queries) != 1 || strings.Contains(queries[0], `"access_token"`) {
		t.Errorf("the plain column is still read: %v", queries)
	}
}
