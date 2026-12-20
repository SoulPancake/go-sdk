// Command adapter exposes the Go SDK over the conformance adapter protocol.
// It uses the SDK's public API only.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/openfga/go-sdk/credentials"
)

var capabilities = []string{
	"check", "write", "read", "create_store", "write_authorization_model",
	"streamed_list_objects", "raw_request", "raw_request_streamed", "timeout",
}

// config is the harness's client config. Unknown keys are rejected, so a
// setting the SDK cannot express fails the scenario instead of being ignored.
type config struct {
	ApiUrl               string `json:"api_url"`
	StoreId              string `json:"store_id"`
	AuthorizationModelId string `json:"authorization_model_id"`
	Credentials          *struct {
		Method       string `json:"method"`
		ApiToken     string `json:"api_token"`
		TokenIssuer  string `json:"token_issuer"`
		Audience     string `json:"audience"`
		ClientId     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Scopes       string `json:"scopes"`
	} `json:"credentials"`
	MaxRetry       *int              `json:"max_retry"`
	MinWaitMs      *int              `json:"min_wait_ms"`
	DefaultHeaders map[string]string `json:"default_headers"`
}

type server struct {
	mu      sync.Mutex
	next    int
	clients map[string]*client.OpenFgaClient
}

func main() {
	s := &server{clients: map[string]*client.OpenFgaClient{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /capabilities", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"capabilities": capabilities})
	})
	mux.HandleFunc("POST /clients", s.create)
	mux.HandleFunc("POST /clients/{id}/{op}", s.run)
	mux.HandleFunc("DELETE /clients/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		delete(s.clients, r.PathValue("id"))
		s.mu.Unlock()
		reply(w, map[string]any{})
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), mux))
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var cfg config
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		http.Error(w, "unsupported config: "+err.Error(), http.StatusBadRequest)
		return
	}
	sdkCfg := &client.ClientConfiguration{
		ApiUrl:               cfg.ApiUrl,
		StoreId:              cfg.StoreId,
		AuthorizationModelId: cfg.AuthorizationModelId,
		DefaultHeaders:       cfg.DefaultHeaders,
	}
	if cfg.MaxRetry != nil || cfg.MinWaitMs != nil {
		retry := openfga.RetryParams{MaxRetry: 3, MinWaitInMs: 100}
		if cfg.MaxRetry != nil {
			retry.MaxRetry = *cfg.MaxRetry
		}
		if cfg.MinWaitMs != nil {
			retry.MinWaitInMs = *cfg.MinWaitMs
		}
		sdkCfg.RetryParams = &retry
	}
	if c := cfg.Credentials; c != nil {
		creds := &credentials.Credentials{Config: &credentials.Config{
			ApiToken:                        c.ApiToken,
			ClientCredentialsApiTokenIssuer: c.TokenIssuer,
			ClientCredentialsApiAudience:    c.Audience,
			ClientCredentialsClientId:       c.ClientId,
			ClientCredentialsClientSecret:   c.ClientSecret,
			ClientCredentialsScopes:         c.Scopes,
		}}
		switch c.Method {
		case "none", "":
			creds.Method = credentials.CredentialsMethodNone
		case "api_token":
			creds.Method = credentials.CredentialsMethodApiToken
		case "client_credentials":
			creds.Method = credentials.CredentialsMethodClientCredentials
		default:
			http.Error(w, "unsupported credentials method "+c.Method, http.StatusBadRequest)
			return
		}
		sdkCfg.Credentials = creds
	}

	fga, err := client.NewSdkClient(sdkCfg)
	if err != nil {
		reply(w, map[string]any{"error": toError(err)})
		return
	}
	s.mu.Lock()
	s.next++
	id := strconv.Itoa(s.next)
	s.clients[id] = fga
	s.mu.Unlock()
	reply(w, map[string]any{"id": id})
}

func (s *server) run(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	fga := s.clients[r.PathValue("id")]
	s.mu.Unlock()
	if fga == nil {
		http.Error(w, "unknown client", http.StatusNotFound)
		return
	}
	var in struct {
		Args      json.RawMessage `json:"args"`
		TimeoutMs int             `json:"timeout_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	if in.TimeoutMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(in.TimeoutMs)*time.Millisecond)
		defer cancel()
	}
	op, ok := operations[r.PathValue("op")]
	if !ok {
		http.Error(w, "unsupported operation "+r.PathValue("op"), http.StatusBadRequest)
		return
	}
	result, err := op(ctx, fga, in.Args)
	var argsErr *argsError
	switch {
	case errors.As(err, &argsErr):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		reply(w, map[string]any{"error": toError(err)})
	default:
		reply(w, map[string]any{"result": result})
	}
}

// argsError marks arguments the adapter could not read: a harness problem,
// not an SDK result.
type argsError struct{ err error }

func (e *argsError) Error() string { return "bad args: " + e.err.Error() }

func decode(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &argsError{err}
	}
	return nil
}

// target holds the per-call store and model overrides every operation accepts.
type target struct {
	StoreId              *string `json:"store_id"`
	AuthorizationModelId *string `json:"authorization_model_id"`
}

type tupleKey struct {
	User     string `json:"user"`
	Relation string `json:"relation"`
	Object   string `json:"object"`
}

var operations = map[string]func(context.Context, *client.OpenFgaClient, json.RawMessage) (any, error){
	"check": func(ctx context.Context, fga *client.OpenFgaClient, raw json.RawMessage) (any, error) {
		var args struct {
			target
			TupleKey tupleKey `json:"tuple_key"`
		}
		if err := decode(raw, &args); err != nil {
			return nil, err
		}
		return fga.Check(ctx).
			Body(client.ClientCheckRequest{User: args.TupleKey.User, Relation: args.TupleKey.Relation, Object: args.TupleKey.Object}).
			Options(client.ClientCheckOptions{StoreId: args.StoreId, AuthorizationModelId: args.AuthorizationModelId}).
			Execute()
	},
	"write": func(ctx context.Context, fga *client.OpenFgaClient, raw json.RawMessage) (any, error) {
		var args struct {
			target
			Writes *struct {
				TupleKeys []client.ClientTupleKey `json:"tuple_keys"`
			} `json:"writes"`
			Deletes *struct {
				TupleKeys []client.ClientTupleKeyWithoutCondition `json:"tuple_keys"`
			} `json:"deletes"`
		}
		if err := decode(raw, &args); err != nil {
			return nil, err
		}
		var body client.ClientWriteRequest
		if args.Writes != nil {
			body.Writes = args.Writes.TupleKeys
		}
		if args.Deletes != nil {
			body.Deletes = args.Deletes.TupleKeys
		}
		_, err := fga.Write(ctx).Body(body).
			Options(client.ClientWriteOptions{StoreId: args.StoreId, AuthorizationModelId: args.AuthorizationModelId}).
			Execute()
		return map[string]any{}, err
	},
	"read": func(ctx context.Context, fga *client.OpenFgaClient, raw json.RawMessage) (any, error) {
		var args struct {
			target
			TupleKey client.ClientReadRequest `json:"tuple_key"`
		}
		if err := decode(raw, &args); err != nil {
			return nil, err
		}
		return fga.Read(ctx).Body(args.TupleKey).Options(client.ClientReadOptions{StoreId: args.StoreId}).Execute()
	},
	"create_store": func(ctx context.Context, fga *client.OpenFgaClient, raw json.RawMessage) (any, error) {
		var args client.ClientCreateStoreRequest
		if err := decode(raw, &args); err != nil {
			return nil, err
		}
		return fga.CreateStore(ctx).Body(args).Execute()
	},
	"write_authorization_model": func(ctx context.Context, fga *client.OpenFgaClient, raw json.RawMessage) (any, error) {
		var t target
		var model client.ClientWriteAuthorizationModelRequest
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, &argsError{err}
		}
		if err := json.Unmarshal(raw, &model); err != nil {
			return nil, &argsError{err}
		}
		return fga.WriteAuthorizationModel(ctx).Body(model).
			Options(client.ClientWriteAuthorizationModelOptions{StoreId: t.StoreId}).Execute()
	},
	"streamed_list_objects": func(ctx context.Context, fga *client.OpenFgaClient, raw json.RawMessage) (any, error) {
		var args struct {
			target
			client.ClientStreamedListObjectsRequest
		}
		if err := decode(raw, &args); err != nil {
			return nil, err
		}
		stream, err := fga.StreamedListObjects(ctx).Body(args.ClientStreamedListObjectsRequest).
			Options(client.ClientStreamedListObjectsOptions{StoreId: args.StoreId, AuthorizationModelId: args.AuthorizationModelId}).
			Execute()
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		objects := []string{}
		for {
			select {
			case obj, ok := <-stream.Objects:
				if !ok {
					return map[string]any{"objects": objects}, nil
				}
				objects = append(objects, obj.Object)
			case err := <-stream.Errors:
				if err != nil {
					return nil, err
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	},
	"raw_request": func(ctx context.Context, fga *client.OpenFgaClient, raw json.RawMessage) (any, error) {
		req, err := rawRequest(raw)
		if err != nil {
			return nil, err
		}
		resp, err := fga.GetAPIExecutor().Execute(ctx, req)
		if err != nil {
			return nil, err
		}
		var body any
		json.Unmarshal(resp.Body, &body)
		return map[string]any{"status": resp.StatusCode, "body": body}, nil
	},
	"raw_request_streamed": func(ctx context.Context, fga *client.OpenFgaClient, raw json.RawMessage) (any, error) {
		req, err := rawRequest(raw)
		if err != nil {
			return nil, err
		}
		stream, err := fga.GetAPIExecutor().ExecuteStreaming(ctx, req, 10)
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		results := []any{}
		for {
			select {
			case line, ok := <-stream.Results:
				if !ok {
					return map[string]any{"results": results}, nil
				}
				var v any
				json.Unmarshal(line, &v)
				results = append(results, v)
			case err := <-stream.Errors:
				if err != nil {
					return nil, err
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	},
}

func rawRequest(raw json.RawMessage) (openfga.APIExecutorRequest, error) {
	var args struct {
		Method string `json:"method"`
		Path   string `json:"path"`
		Body   any    `json:"body"`
	}
	if err := decode(raw, &args); err != nil {
		return openfga.APIExecutorRequest{}, err
	}
	return openfga.NewAPIExecutorRequestBuilder("RawRequest", args.Method, args.Path).WithBody(args.Body).Build(), nil
}

// toError reports an SDK error with its HTTP status, 0 when there is none.
func toError(err error) map[string]any {
	status := 0
	var withStatus interface{ ResponseStatusCode() int }
	if errors.As(err, &withStatus) {
		status = withStatus.ResponseStatusCode()
	}
	return map[string]any{"status": status, "message": fmt.Sprint(err)}
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
