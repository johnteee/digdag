package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lib/pq"
	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

// One parameter backend per site. PostgreSQL uses its own pool, never
// the journal's fenced writer. Redis connections last for one task.
type paramServer struct {
	redis             *redisParams
	db                *sql.DB
	acquire, validate time.Duration
	ready             atomic.Bool
}

func newParamServer(settings map[string]string, access config.ServiceAccess) (*paramServer, error) {
	if settings == nil {
		return nil, nil
	}
	switch settings["type"] {
	case "":
		return nil, errors.New("param_server.type is required")
	case "redis":
		return newRedisParams(settings, access.RedisParams)
	case "postgresql":
	default:
		return nil, errors.New("unsupported param_server.type: use postgresql or redis")
	}
	conn, pool, err := paramSettings(settings)
	if err != nil {
		return nil, err
	}
	connector, err := newPGConnector(conn, "param_server", access.PostgresParams)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector) // no connection or DDL during preview or replay
	db.SetMaxOpenConns(pool["maximumPoolSize"])
	// database/sql retains idle connections on demand; it doesn't prefill.
	db.SetMaxIdleConns(pool["minimumPoolSize"])
	db.SetConnMaxIdleTime(time.Duration(pool["idleTimeout"]) * time.Second)
	return &paramServer{db: db, acquire: time.Duration(pool["connectionTimeout"]) * time.Second,
		validate: time.Duration(pool["validationTimeout"]) * time.Second}, nil
}

func paramSettings(settings map[string]string) (map[string]string, map[string]int, error) {
	pool := map[string]int{"connectionTimeout": 30, "validationTimeout": 5, "idleTimeout": 600, "maximumPoolSize": 32, "minimumPoolSize": 0}
	conn := make(map[string]string)
	for k, v := range settings {
		if _, ok := pool[k]; !ok {
			conn[k] = v
			continue
		}
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 || n == 0 && k != "idleTimeout" && k != "minimumPoolSize" {
			return nil, nil, fmt.Errorf("invalid param_server.%s", k)
		}
		pool[k] = int(n)
	}
	if _, ok := settings["minimumPoolSize"]; !ok {
		pool["minimumPoolSize"] = pool["maximumPoolSize"]
	}
	if pool["minimumPoolSize"] > pool["maximumPoolSize"] {
		return nil, nil, errors.New("param_server.minimumPoolSize exceeds param_server.maximumPoolSize")
	}
	return conn, pool, nil
}

// lib/pq sets its own deadline for login and cancels a ping by dialing
// another connection. Neither bounds a read from an unresponsive peer.
// Only during checkout can we safely interrupt the socket this way.
type paramConnector struct {
	pq.Connector
	timeout      time.Duration
	history, tls bool
	cert         string
}

// Use a private copy of the connector for each dial. Only the initial
// socket belongs to this connection, not any later cancellation requests.
func (c paramConnector) Connect(ctx context.Context) (driver.Conn, error) {
	var pc paramConn
	var stop func() bool
	d := &paramDialer{timeout: c.timeout, history: c.history, tls: c.tls, cert: c.cert, login: func(socket net.Conn) {
		pc.socket = socket
		stop = context.AfterFunc(ctx, pc.disconnect)
	}}
	c.Dialer(d)
	conn, err := c.Connector.Connect(ctx)
	d.login = nil
	if stop != nil && !stop() {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	pc.pqConn = conn.(pqConn)
	return &pc, nil
}

// Forward lib/pq's context-aware operations and pool health checks.
type pqConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
	driver.Pinger
}

type paramConn struct {
	pqConn
	socket net.Conn
}

func (c *paramConn) disconnect() { c.socket.Close() }

func (c *paramConn) Ping(ctx context.Context) error {
	stop := context.AfterFunc(ctx, c.disconnect)
	err := c.pqConn.Ping(context.Background()) // no second dial for an empty query
	if !stop() || ctx.Err() != nil {
		return driver.ErrBadConn
	}
	return err
}

// Keep the original TLS identity and pin cancellation to the login peer.
// lib/pq clears the login deadline after startup. Subsequent socket I/O,
// including waiting for a COMMIT reply, needs its own inactivity bound.
type paramDialer struct {
	timeout      time.Duration
	history, tls bool
	cert, peer   string
	login        func(net.Conn)
}

func (d *paramDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialTimeout(network, address, d.timeout)
}

func (d *paramDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func (d *paramDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" {
		return nil, errors.New("PostgreSQL requires TCP")
	}
	if d.peer != "" {
		address = d.peer
	} else if port, ok := strings.CutPrefix(address, "localhost:"); ok && !d.history {
		address = "127.0.0.1:" + port
	}
	conn, err := dialService(ctx, address)
	if err != nil {
		return nil, err
	}
	// A pool may connect long after startup or after certificate rotation.
	if d.tls {
		if err := checkPGCertificate(d.cert, "PostgreSQL"); err != nil {
			conn.Close()
			return nil, err
		}
	}
	if d.login != nil {
		d.peer = conn.RemoteAddr().String()
		d.login(conn)
	}
	return &paramSocket{Conn: conn, timeout: d.timeout}, nil
}

type paramSocket struct {
	net.Conn
	timeout time.Duration
	started bool
}

func (c *paramSocket) SetDeadline(t time.Time) error {
	c.started = t.IsZero()
	return c.Conn.SetDeadline(t)
}

func (c *paramSocket) Read(b []byte) (int, error) {
	if c.started {
		if err := c.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
			return 0, err
		}
	}
	return c.Conn.Read(b)
}

func (c *paramSocket) Write(b []byte) (int, error) {
	if c.started {
		if err := c.SetWriteDeadline(time.Now().Add(c.timeout)); err != nil {
			return 0, err
		}
	}
	return c.Conn.Write(b)
}

// Serialize concurrent first use, including from other Go processes. Take
// the history bootstrap lock only for this transaction, never wait on a
// live history writer. Do not repair, truncate or migrate existing tables.
func initializeParams(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(1684629351,2)`); err != nil {
		return errors.New("cannot lock param_server database")
	}
	var separate, exists, foreign bool
	err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(1684629351,1), to_regclass('public.params') IS NOT NULL,
		EXISTS (SELECT FROM pg_namespace WHERE nspname !~ '^pg_' AND nspname NOT IN ('information_schema','public'))
		OR EXISTS (SELECT FROM pg_class WHERE relnamespace='public'::regnamespace AND NOT
			((relname='params' AND relkind='r' AND relpersistence='p' AND NOT relrowsecurity AND NOT relhasrules AND NOT relhastriggers)
			OR (relname='params_site_id_key_uniq' AND relkind='i')))
		OR EXISTS (SELECT FROM pg_proc WHERE pronamespace='public'::regnamespace)
		OR EXISTS (SELECT FROM pg_type WHERE typnamespace='public'::regnamespace AND typname NOT IN ('params','_params'))`).Scan(&separate, &exists, &foreign)
	if err != nil || !separate || foreign {
		return errors.New("param_server requires a dedicated database, separate from history")
	}
	if !exists {
		_, err := tx.ExecContext(ctx, `CREATE TABLE public.params (
			key text NOT NULL, value text NOT NULL, value_type int NOT NULL, site_id integer,
			updated_at timestamptz NOT NULL, created_at timestamptz NOT NULL,
			CONSTRAINT params_site_id_key_uniq UNIQUE(site_id,key))`)
		if err != nil {
			return errors.New("cannot create param_server table public.params")
		}
		return nil
	}
	var valid bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_constraint WHERE conrelid='public.params'::regclass
		AND conname='params_site_id_key_uniq' AND contype='u' AND NOT condeferrable AND conkey=ARRAY[4,1]::smallint[])
		AND count(*)=6 AND bool_and((attnum,attname,atttypid,attnotnull) IN (
			(1,'key','text'::regtype,true), (2,'value','text'::regtype,true), (3,'value_type','int'::regtype,true),
			(4,'site_id','int'::regtype,false), (5,'updated_at','timestamptz'::regtype,true), (6,'created_at','timestamptz'::regtype,true)))
		FROM pg_attribute WHERE attrelid='public.params'::regclass AND attnum>0 AND NOT attisdropped`).Scan(&valid)
	if err != nil || !valid {
		return errors.New("incompatible param_server table public.params")
	}
	return nil
}

func (p *paramServer) checkout(ctx context.Context) (*sql.Conn, error) {
	acquire, cancel := context.WithTimeout(ctx, p.acquire)
	defer cancel()
	for {
		conn, err := p.db.Conn(acquire)
		if err != nil {
			return nil, errors.New("param_server connection failed; check settings, credentials and TLS")
		}
		validate, stop := context.WithTimeout(acquire, p.validate)
		err = conn.PingContext(validate)
		stop()
		if err == nil && acquire.Err() == nil {
			return conn, nil
		}
		conn.Close()
		// database/sql discards a bad connection. Only replace it before
		// BEGIN, without resetting the checkout deadline or retrying work.
		if !errors.Is(err, driver.ErrBadConn) || acquire.Err() != nil {
			return nil, errors.New("param_server connection validation failed")
		}
	}
}

func (p *paramServer) operate(ctx context.Context, task *workflow.Task, all *config.Object) (*config.Object, error) {
	if p.redis != nil {
		return p.redis.operate(ctx, task, all)
	}
	conn, err := p.checkout(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.New("cannot start param_server transaction")
	}
	defer tx.Rollback()
	first := !p.ready.Load()
	if first {
		if err := initializeParams(ctx, tx); err != nil {
			return nil, err
		}
	}
	store, err := applyParams(task, all, func(key, dest string, store *config.Object) (*config.Object, error) {
		return getParam(ctx, tx, key, dest, store)
	}, func(key, value string) error {
		return setParam(ctx, tx, key, value)
	})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		// Neither the pool nor _retry may repeat a possibly committed write.
		return nil, fmt.Errorf("param_server commit: %w", run.ErrUnknown)
	}
	if first {
		p.ready.Store(true)
	}
	return store, nil
}

func applyParams(task *workflow.Task, all *config.Object,
	get func(key, dest string, store *config.Object) (*config.Object, error),
	set func(key, value string) error,
) (*config.Object, error) {
	// OperatorManager rebuilds local config from the original keys and the
	// evaluated values. Inherited fields and synthesized _type/_command are
	// not entries. Explicit local settings (even a scalar _retry) are.
	var store *config.Object
	if task.Operator == "param_get" {
		store = &config.Object{}
	}
	anyKey := false
	for _, f := range task.Local.Fields {
		v := all.Get(f.Key)
		if v == nil {
			continue
		}
		anyKey = true
		var err error
		text, ok := v.(string)
		if !ok {
			switch v.(type) {
			case *config.Object, []any:
				return nil, errors.New("parameter values and destinations must be scalars")
			}
			text, err = config.JSON(v)
			if err != nil {
				return nil, errors.New("invalid parameter scalar")
			}
		}
		if store != nil {
			store, err = get(f.Key, text, store)
		} else {
			err = set(f.Key, text)
		}
		if err != nil {
			return nil, err
		}
	}
	if !anyKey {
		return nil, errors.New("no key is set. (config)")
	}
	if store != nil {
		if err := workflow.ValidateParams(store); err != nil {
			return nil, fmt.Errorf("param_get> store parameters: %w", err)
		}
	}
	return store, nil
}

type paramValue struct {
	Value string `json:"value"`
}

func setParam(ctx context.Context, tx *sql.Tx, key, value string) error {
	payload, err := config.JSON(paramValue{value})
	if err != nil {
		return errors.New("cannot encode parameter value")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO public.params (key,value,value_type,site_id,created_at,updated_at)
		VALUES ($1,$2,0,0,now(),now()) ON CONFLICT ON CONSTRAINT params_site_id_key_uniq
		DO UPDATE SET value=excluded.value,updated_at=now()`, key, payload)
	if err != nil {
		return errors.New("param_set> write failed")
	}
	return nil
}

func getParam(ctx context.Context, tx *sql.Tx, key, dest string, store *config.Object) (*config.Object, error) {
	var payload string
	var kind int
	err := tx.QueryRowContext(ctx, `SELECT value,value_type FROM public.params WHERE key=$1 AND site_id=0
		AND updated_at + INTERVAL '7776000 seconds' >= now()`, key).Scan(&payload, &kind)
	if err == sql.ErrNoRows {
		store.Set(dest, "")
		return store, nil
	}
	if err != nil {
		return nil, errors.New("param_get> read failed")
	}
	if kind != 0 && kind != 1 {
		return nil, errors.New("param_get> invalid value_type")
	}
	value, err := config.DecodeJSON(strings.NewReader(payload))
	if err != nil {
		return nil, errors.New("param_get> invalid stored JSON")
	}
	return storeParam(store, dest, value), nil
}

func storeParam(store *config.Object, dest string, value any) *config.Object {
	// Java Config.set removes a key for an absent node but keeps JSON null.
	obj, ok := value.(*config.Object)
	if !ok || !obj.Has("value") {
		return store.Without(dest)
	}
	store.Set(dest, obj.Get("value"))
	return store
}
