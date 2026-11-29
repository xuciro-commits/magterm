package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"quickrun/internal/engine"
	"quickrun/internal/gateway"
)

func namedMCP(args []string) error {
	f := flag.NewFlagSet("mcp", flag.ContinueOnError)
	name := f.String("client", "", "本地客户端名称")
	home := f.String("home", engine.DefaultDir(), "本机数据目录")
	base := f.String("url", defaultURL, "本机服务地址")
	if e := f.Parse(args); e != nil {
		return e
	}
	if *name == "" || f.NArg() != 0 {
		return errors.New("请指定 --client")
	}
	u, e := validateBase(*base)
	if e != nil {
		return e
	}
	token, e := engine.ReadLocalToken(*home, *name)
	if e != nil {
		return e
	}
	remote := gateway.NewRemote(u, token)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	raw, e := remote.Request(ctx, http.MethodGet, "/api/v1/me", nil)
	cancel()
	if e != nil {
		return e
	}
	var me struct {
		Name  string `json:"name"`
		Admin bool   `json:"admin"`
	}
	if e = json.Unmarshal(raw, &me); e != nil || me.Admin || me.Name != *name {
		return errors.New("本地客户端授权不匹配")
	}
	seen := func(ctx context.Context) {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, _ = remote.Request(c, http.MethodPost, "/api/v1/integrations/local/seen", nil)
	}
	srv := gateway.NewMCPWithOptions(func(ctx context.Context, name string, raw json.RawMessage) (any, error) {
		v, e := remote.Dispatch(ctx, name, raw)
		if e == nil {
			seen(ctx)
		}
		return v, e
	}, &mcp.ServerOptions{InitializedHandler: func(ctx context.Context, _ *mcp.InitializedRequest) { seen(ctx) }})
	return srv.Run(context.Background(), &mcp.StdioTransport{})
}
