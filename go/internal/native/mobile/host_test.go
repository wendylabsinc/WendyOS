package mobile

import "github.com/wendylabsinc/wendy/go/internal/native/host"

func newTestClient() *Client { return New(host.Services{}) }
