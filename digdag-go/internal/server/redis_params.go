package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/treasure-data/digdag/digdag-go/internal/config"
	"github.com/treasure-data/digdag/digdag-go/internal/run"
	"github.com/treasure-data/digdag/digdag-go/internal/workflow"
)

type redisParams struct {
	address, password string
	tls               *tls.Config
}

func newRedisParams(settings map[string]string, allowed config.Endpoints) (*paramServer, error) {
	for key := range settings {
		switch key {
		case "type", "host", "port", "password", "ssl":
		default:
			return nil, fmt.Errorf("unsupported param_server.%s for Redis", key)
		}
	}
	host := settings["host"]
	if host == "localhost" {
		host = "127.0.0.1"
	}
	port := "6379"
	if raw, ok := settings["port"]; ok {
		n, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || n == 0 {
			return nil, errors.New("invalid param_server.port")
		}
		port = strconv.FormatUint(n, 10)
	}
	if !loopback(host) {
		if !allowed.Allows(host, port) {
			return nil, errors.New("param_server.host must be loopback or localhost, or an explicitly allowed Redis endpoint")
		}
		if settings["ssl"] != "true" {
			return nil, errors.New("remote Redis requires param_server.ssl=true")
		}
	}
	password, auth := settings["password"]
	if auth && password == "" {
		return nil, errors.New("param_server.password must not be empty")
	}
	r := &redisParams{address: net.JoinHostPort(host, port), password: password}
	if ssl, ok := settings["ssl"]; ok {
		switch ssl {
		case "true":
			r.tls = &tls.Config{ServerName: settings["host"], MinVersion: tls.VersionTLS12}
		case "false":
		default:
			return nil, errors.New("param_server.ssl expects true or false")
		}
	}
	return &paramServer{redis: r}, nil
}

func (r *redisParams) operate(ctx context.Context, task *workflow.Task, all *config.Object) (*config.Object, error) {
	const timeout = 2 * time.Second
	deadline, cancel := context.WithTimeout(ctx, timeout)
	socket, err := dialService(deadline, r.address)
	if err == nil && r.tls != nil {
		secure := tls.Client(socket, r.tls)
		err = secure.HandshakeContext(deadline)
		if err != nil {
			socket.Close()
		}
		socket = secure
	}
	cancel()
	if err != nil {
		return nil, errors.New("param_server Redis connection failed; check settings and TLS")
	}
	// A private socket lets cancellation interrupt any command, including
	// AUTH and EXEC. Closing it before EXEC discards the queued writes.
	conn := redis.NewConn(socket, timeout, timeout)
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	if r.password != "" {
		if reply, err := conn.Do("AUTH", r.password); err != nil || reply != "OK" {
			return nil, errors.New("param_server Redis authentication failed")
		}
	}
	queued := 0
	store, err := applyParams(task, all, func(key, dest string, store *config.Object) (*config.Object, error) {
		return getRedisParam(conn, key, dest, store)
	}, func(key, value string) error {
		// Never pipeline writes past an unconfirmed MULTI. If the server
		// rejected it, those SETEX commands would take effect immediately.
		if queued == 0 {
			if reply, err := conn.Do("MULTI"); err != nil || reply != "OK" {
				return errors.New("cannot start param_server Redis transaction")
			}
		}
		payload, err := config.JSON(struct {
			Type  int        `json:"value_type"`
			Value paramValue `json:"value"`
		}{0, paramValue{value}})
		if err != nil {
			return errors.New("cannot encode parameter value")
		}
		if reply, err := conn.Do("SETEX", "0:"+key, 7776000, payload); err != nil || reply != "QUEUED" {
			return errors.New("param_set> Redis queue failed")
		}
		queued++
		return nil
	})
	if err != nil || queued == 0 {
		return store, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reply, err := conn.Do("EXEC")
	return nil, redisCommitResult(queued, reply, err)
}

func redisCommitResult(queued int, reply any, err error) error {
	// A top-level rejection means EXEC didn't run. A transport failure or
	// an incomplete reply cannot establish which writes took effect.
	if _, rejected := err.(redis.Error); rejected {
		return errors.New("param_set> Redis transaction rejected")
	}
	replies, ok := reply.([]any)
	if err != nil || !ok || len(replies) != queued {
		return fmt.Errorf("param_server Redis EXEC: %w", run.ErrUnknown)
	}
	failed := 0
	for _, item := range replies {
		if _, rejected := item.(redis.Error); rejected {
			failed++
		} else if item != "OK" {
			return fmt.Errorf("param_server Redis EXEC: %w", run.ErrUnknown)
		}
	}
	if failed == queued {
		return errors.New("param_set> Redis writes failed")
	}
	if failed != 0 {
		// Redis does not roll back successful siblings on a command error.
		return fmt.Errorf("param_server Redis partial write: %w", run.ErrUnknown)
	}
	return nil
}

func getRedisParam(conn redis.Conn, key, dest string, store *config.Object) (*config.Object, error) {
	payload, err := redis.Bytes(conn.Do("GET", "0:"+key))
	if err == redis.ErrNil {
		store.Set(dest, "")
		return store, nil
	}
	if err != nil {
		return nil, errors.New("param_get> Redis read failed")
	}
	data, err := config.DecodeJSON(bytes.NewReader(payload))
	record, ok := data.(*config.Object)
	if err != nil || !ok || !record.Has("value") || !record.Has("value_type") {
		return nil, errors.New("param_get> invalid Redis record")
	}
	if !validRedisType(record.Get("value_type")) {
		return nil, errors.New("param_get> invalid value_type")
	}
	return storeParam(store, dest, record.Get("value")), nil
}

// RedisParamServerClient calls JsonNode.asInt() before checking the two
// supported codes. It truncates fractions and defaults nonnumeric text,
// containers and null to zero. The inner JSON value keeps its own type.
func validRedisType(value any) bool {
	switch v := value.(type) {
	case int64:
		return v == 0 || v == 1
	case float64:
		return v > -1 && v < 2
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err != nil || n > -1 && n < 2
	case nil, bool, *config.Object, []any:
		return true
	default:
		return false
	}
}
