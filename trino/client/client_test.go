package client

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	log "github.com/sirupsen/logrus"

	mocktrino "github.com/kanopy-platform/go-library/trino/testing"
	trinodriver "github.com/trinodb/trino-go-client/trino"
)

func testURI(username, password, server string) string {
	return fmt.Sprintf("https://%s:%s@%s", username, password, server)
}

func defaultTestURI() string {
	return testURI("my-account@example.com", "password", "trino.example.com:443?catalog=test")
}

func TestNew(t *testing.T) {
	t.Parallel()

	uri := defaultTestURI()

	c, err := New(uri)
	assert.NoError(t, err)
	assert.Equal(t, uri, c.config.ServerURI)
}

func TestWithCustomClient(t *testing.T) {
	t.Parallel()

	customClientName := "custom"

	c, err := New(defaultTestURI(), WithCustomClient(customClientName, http.DefaultClient))
	require.NoError(t, err)
	assert.Equal(t, c.config.CustomClientName, customClientName)
}

func TestConnectionConfig(t *testing.T) {
	t.Parallel()

	testcases := map[string]struct {
		username  string
		password  string
		server    string
		encrypted bool
		expected  string
		err       bool
	}{
		"valid connection with username and password": {
			username:  "foo",
			password:  "bar",
			server:    "trino.example.com:443?catalog=test",
			encrypted: true,
			expected:  "https://foo:bar@trino.example.com:443?catalog=test",
		},
		"valid no user encrypted": {
			username:  "",
			password:  "",
			server:    "trino.example.com:443?catalog=test",
			encrypted: true,
			expected:  "https://trino.example.com:443?catalog=test",
		},
		"invalid no servername": {
			username:  "foo",
			password:  "bar",
			server:    "",
			encrypted: true,
			err:       true,
		},
		"invalid no user with password": {
			username:  "",
			password:  "bar",
			server:    "trino.example.com:443?catalog=test",
			encrypted: true,
			err:       true,
		},
		"invalid no password with user": {
			username:  "foo",
			password:  "",
			server:    "trino.example.com:443?catalog=test",
			encrypted: true,
			err:       true,
		},
		"invalid user and unencrypted": {
			username:  "foo",
			password:  "bar",
			server:    "trino.example.com:443?catalog=test",
			encrypted: false,
			err:       true,
		},
	}

	for name, tc := range testcases {
		conConf := NewConnectionConfig(WithUser(tc.username), WithPassword(tc.password), WithServerHost(tc.server), WithEncrypted(tc.encrypted))

		serverURI, err := conConf.Parse()
		if tc.err {
			assert.Error(t, err, name)
			assert.Empty(t, serverURI, name)
			continue
		}
		require.NoError(t, err, name)
		assert.Equal(t, tc.expected, serverURI, name)
	}
}

func TestClientRetry(t *testing.T) {
	driver := mocktrino.MockDriver{}
	sql.Register("mock_trino", &driver)

	testcases := map[string]struct {
		retryCount int
		err        bool
	}{
		"retry 0 times": {
			retryCount: 0,
			err:        true,
		},
		"retry 1 time": {
			retryCount: 1,
			err:        true,
		},
		"retry 2 times": {
			retryCount: 2,
			err:        false,
		},
	}

	for name, tc := range testcases {

		ctx := context.Background()
		stmt := mocktrino.MockStmt{
			Rows: []*mocktrino.StubRows{
				nil,
				nil,
				{},
			},
			Err: []error{
				fmt.Errorf("mock error"),
				fmt.Errorf("mock error"),
				nil,
			},
		}
		conn := mocktrino.MockConn{
			Stmt: &stmt,
		}
		driver.Conn = &conn

		db, err := sql.Open("mock_trino", "mock://")
		require.NoError(t, err, name)

		client := &Client{
			conn:       db,
			retryCount: tc.retryCount,
		}

		rows, err := client.Query(ctx, "SELECT 1")
		if tc.err {
			assert.Error(t, err, name)
			assert.Nil(t, rows, name)
			continue
		}
		require.NoError(t, err, name)
		assert.NotNil(t, rows, name)
	}
}

func TestQueryRetriesTransientErrors(t *testing.T) {
	driver := mocktrino.MockDriver{}
	sql.Register("mock_trino_transient_errors", &driver)

	logOutput := &bytes.Buffer{}
	defer log.SetOutput(os.Stderr)
	log.SetOutput(logOutput)

	testcases := map[string]struct {
		err error
	}{
		"retries 5xx responses": {
			err: &trinodriver.ErrQueryFailed{StatusCode: http.StatusServiceUnavailable, Reason: errors.New("service unavailable")},
		},
		"retries 429 responses": {
			err: &trinodriver.ErrQueryFailed{StatusCode: http.StatusTooManyRequests, Reason: errors.New("throttled")},
		},
		"retries transport errors": {
			err: &trinodriver.ErrQueryFailed{Reason: errors.New("connection refused")},
		},
		"retries query failures reported in 200 responses": {
			err: &trinodriver.ErrQueryFailed{StatusCode: http.StatusOK, Reason: errors.New("NO_NODES_AVAILABLE")},
		},
	}

	for name, tc := range testcases {
		logOutput.Reset()

		stmt := mocktrino.MockStmt{
			Rows: []*mocktrino.StubRows{nil, {}},
			Err:  []error{tc.err, nil},
		}
		conn := mocktrino.MockConn{Stmt: &stmt}
		driver.Conn = &conn

		db, err := sql.Open("mock_trino_transient_errors", "mock://")
		require.NoError(t, err, name)

		client := &Client{conn: db, retryCount: 5}
		rows, err := client.Query(context.Background(), "SELECT 1")
		require.NoError(t, err, name)
		assert.NotNil(t, rows, name)
		assert.Contains(t, logOutput.String(), "trino query attempt 1 failed", name)
	}
}

func TestQueryFailsFastOnClientErrors(t *testing.T) {
	driver := mocktrino.MockDriver{}
	sql.Register("mock_trino_client_errors", &driver)

	logOutput := &bytes.Buffer{}
	defer log.SetOutput(os.Stderr)
	log.SetOutput(logOutput)

	testcases := map[string]struct {
		statusCode int
	}{
		"400": {statusCode: http.StatusBadRequest},
		"401": {statusCode: http.StatusUnauthorized},
		"403": {statusCode: http.StatusForbidden},
	}

	for name, tc := range testcases {
		logOutput.Reset()

		stmt := mocktrino.MockStmt{
			Rows: []*mocktrino.StubRows{{}},
			Err:  []error{&trinodriver.ErrQueryFailed{StatusCode: tc.statusCode, Reason: errors.New("request rejected")}},
		}
		conn := mocktrino.MockConn{Stmt: &stmt}
		driver.Conn = &conn

		db, err := sql.Open("mock_trino_client_errors", "mock://")
		require.NoError(t, err, name)

		client := &Client{conn: db, retryCount: 5}
		rows, err := client.Query(context.Background(), "SELECT 1")
		require.Error(t, err, name)
		assert.Nil(t, rows, name)
		assert.Contains(t, err.Error(), "query failed after 1 attempts", name)
		assert.Contains(t, logOutput.String(), "trino query attempt 1 failed", name)
		assert.NotContains(t, logOutput.String(), "trino query attempt 2 failed", name)
	}
}

func TestQueryFailsFastOnCancelledContext(t *testing.T) {
	driver := mocktrino.MockDriver{}
	sql.Register("mock_trino_cancelled_context", &driver)

	stmt := mocktrino.MockStmt{
		Rows: []*mocktrino.StubRows{{}},
		Err:  []error{&trinodriver.ErrQueryFailed{Reason: errors.New("connection refused")}},
	}
	conn := mocktrino.MockConn{Stmt: &stmt}
	driver.Conn = &conn

	db, err := sql.Open("mock_trino_cancelled_context", "mock://")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(time.Second, cancel)

	client := &Client{conn: db, retryCount: 5}
	start := time.Now()
	rows, err := client.Query(ctx, "SELECT 1")
	require.Error(t, err)
	assert.Nil(t, rows)
	assert.Contains(t, err.Error(), "query failed after 2 attempts")
	assert.Less(t, time.Since(start), 4*time.Second)
}

func TestDisconnectWithoutConnection(t *testing.T) {
	client := &Client{}
	client.Disconnect()
}

func TestVerifyConnection(t *testing.T) {
	driver := mocktrino.MockDriver{}
	sql.Register("mock_trino_verify", &driver)

	t.Run("succeeds when the server responds", func(t *testing.T) {
		stmt := mocktrino.MockStmt{
			Rows: []*mocktrino.StubRows{{}},
			Err:  []error{nil},
		}
		conn := mocktrino.MockConn{Stmt: &stmt}
		driver.Conn = &conn

		db, err := sql.Open("mock_trino_verify", "mock://")
		require.NoError(t, err)

		client := &Client{conn: db, retryCount: 5}
		assert.NoError(t, client.verify())
	})

	t.Run("fails fast when the server rejects the request", func(t *testing.T) {
		stmt := mocktrino.MockStmt{
			Rows: []*mocktrino.StubRows{{}},
			Err:  []error{&trinodriver.ErrQueryFailed{StatusCode: http.StatusBadRequest, Reason: errors.New("request rejected")}},
		}
		conn := mocktrino.MockConn{Stmt: &stmt}
		driver.Conn = &conn

		db, err := sql.Open("mock_trino_verify", "mock://")
		require.NoError(t, err)

		client := &Client{conn: db, retryCount: 5}
		err = client.verify()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "query failed after 1 attempts")
	})
}
