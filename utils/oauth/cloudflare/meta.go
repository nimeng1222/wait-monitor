package cloudflare

import (
	"github.com/patrickmn/go-cache"
	"github.com/wait/wait/utils/oauth/factory"
)

func init() {
	factory.RegisterOidcProvider(func() factory.IOidcProvider {
		return &Cloudflare{}
	})
}

type Cloudflare struct {
	Addition
	stateCache *cache.Cache
}

type Addition struct {
	TeamDomain string `json:"team_domain" required:"true"`
	PolicyAUD  string `json:"policy_aud" required:"true"`
}