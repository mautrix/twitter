package cookies

import (
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.mau.fi/util/shape"
)

type XCookieName string

const (
	XAuthToken         XCookieName = "auth_token"
	XGuestID           XCookieName = "guest_id"
	XNightMode         XCookieName = "night_mode"
	XGuestToken        XCookieName = "gt"
	XCt0               XCookieName = "ct0"
	XKdt               XCookieName = "kdt"
	XTwid              XCookieName = "twid"
	XLang              XCookieName = "lang"
	XAtt               XCookieName = "att"
	XPersonalizationID XCookieName = "personalization_id"
	XDtabLocal         XCookieName = "dtab_local"
	XGuestIDAds        XCookieName = "guest_id_ads"
	XGuestIDMarketing  XCookieName = "guest_id_marketing"
)

type Cookies struct {
	store map[string]string
	lock  sync.RWMutex
}

func NewCookies(store map[string]string) *Cookies {
	if store == nil {
		store = make(map[string]string)
	}
	return &Cookies{
		store: store,
		lock:  sync.RWMutex{},
	}
}

func NewCookiesFromString(cookieStr string) *Cookies {
	c := NewCookies(nil)
	for _, cookie := range parseCookiesFromString(cookieStr) {
		c.store[cookie.Name] = cookie.Value
	}

	return c
}

func parseCookiesFromString(cookieStr string) []*http.Cookie {
	parsedCookies, err := http.ParseCookie(cookieStr)
	if err == nil {
		return parsedCookies
	}
	setCookie, err := http.ParseSetCookie(cookieStr)
	if err == nil {
		return []*http.Cookie{setCookie}
	}
	cookieStrings := strings.Split(cookieStr, ";")
	cookies := make([]*http.Cookie, 0, len(cookieStrings))
	for _, cookieStr := range cookieStrings {
		cookie, err := http.ParseSetCookie(strings.TrimSpace(cookieStr))
		if err == nil {
			cookies = append(cookies, cookie)
		}
	}
	return cookies
}

func (c *Cookies) String() string {
	c.lock.RLock()
	defer c.lock.RUnlock()
	var out []string
	for k, v := range c.store {
		out = append(out, fmt.Sprintf("%s=%s", k, v))
	}
	return strings.Join(out, "; ")
}

func (c *Cookies) Map() map[string]string {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return maps.Clone(c.store)
}

func (c *Cookies) Replace(store map[string]string) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.store = maps.Clone(store)
}

func (c *Cookies) Names() []string {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return shape.Keys(c.store)
}

func (c *Cookies) IsCookieEmpty(key XCookieName) bool {
	return c.Get(key) == ""
}

func (c *Cookies) Get(key XCookieName) string {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.store[string(key)]
}

func (c *Cookies) Set(key XCookieName, value string) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.store[string(key)] = value
}

func (c *Cookies) UpdateFromResponse(r *http.Response) (changed bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	for _, cookie := range r.Cookies() {
		oldValue, existed := c.store[cookie.Name]
		if cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && cookie.Expires.Before(time.Now())) {
			delete(c.store, cookie.Name)
			changed = changed || existed
		} else {
			c.store[cookie.Name] = cookie.Value
			changed = changed || !existed || oldValue != cookie.Value
		}
	}
	return
}
