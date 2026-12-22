package appakagentadk

import (
	"context"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"google.golang.org/adk/v2/session"
)

// WithRequestHeaders lands the caller and lineage headers of each A2A
// request in session state on every Get and Create. The plugin reads
// the session's user there, and it recognizes a delegated entry by the
// lineage headers and refuses it.
func WithRequestHeaders(service session.Service) session.Service {
	if service == nil {
		return nil
	}
	return requestHeaderSessions{service}
}

type requestHeaderSessions struct{ session.Service }

func (s requestHeaderSessions) Create(ctx context.Context, req *session.CreateRequest) (*session.CreateResponse, error) {
	resp, err := s.Service.Create(ctx, req)
	if err != nil || resp == nil || resp.Session == nil {
		return resp, err
	}
	return resp, landRequestHeaders(ctx, resp.Session)
}

func (s requestHeaderSessions) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	resp, err := s.Service.Get(ctx, req)
	if err != nil || resp == nil || resp.Session == nil {
		return resp, err
	}
	return resp, landRequestHeaders(ctx, resp.Session)
}

// landRequestHeaders replaces what an earlier request landed, so a run
// classifies from its own request only.
func landRequestHeaders(ctx context.Context, sess session.Session) error {
	call, ok := a2asrv.CallContextFrom(ctx)
	if !ok || call.ServiceParams() == nil {
		return nil
	}
	headers := map[string]any{}
	for _, name := range []string{rootHeader, parentHeader, SpawnBindingHeader, UserHeader} {
		if values, ok := call.ServiceParams().Get(name); ok && len(values) > 0 && values[0] != "" {
			headers[name] = values[0]
		}
	}
	return sess.State().Set(headersStateKey, headers)
}
