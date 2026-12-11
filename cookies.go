package main

import (
	"context"
	"encoding/json"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/chromedp"
	"github.com/mailru/easyjson"
)

type simpleCookie struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func getCookies(ctx context.Context, urls []string) ([]simpleCookie, error) {
	params, err := json.Marshal(map[string]any{"urls": urls})
	if err != nil {
		return nil, err
	}
	req := easyjson.RawMessage(params)
	var res easyjson.RawMessage
	err = chromedp.Run(ctx, chromedp.ActionFunc(func(c context.Context) error {
		return cdp.Execute(c, "Network.getCookies", &req, &res)
	}))
	if err != nil {
		return nil, err
	}
	var out struct {
		Cookies []simpleCookie `json:"cookies"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	return out.Cookies, nil
}

func hasGoogleSession(cs []simpleCookie) bool {
	for _, c := range cs {
		switch c.Name {
		case "SID", "SAPISID", "__Secure-1PSID", "__Secure-3PSID":
			return true
		}
	}
	return false
}
