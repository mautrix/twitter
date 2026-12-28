// mautrix-twitter - A Matrix-Twitter puppeting bridge.
// Copyright (C) 2024 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"errors"

	"go.mau.fi/util/exsync"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"
)

type TwitterConnector struct {
	br *bridgev2.Bridge

	Config      Config
	directMedia bool

	groupPortalLocks exsync.KeyedMutex[networkid.PortalKey]
}

var _ bridgev2.NetworkConnector = (*TwitterConnector)(nil)
var _ bridgev2.ProxyingNetwork = (*TwitterConnector)(nil)

func (tc *TwitterConnector) Init(bridge *bridgev2.Bridge) {
	initCapsOnce.Do(initCaps)
	tc.br = bridge
}

var errXChatRemoteEventRejected = errors.New("remote event was not handled")

func xchatRemoteEventError(result bridgev2.EventHandlingResult) error {
	if result.Success {
		return nil
	} else if result.Error != nil {
		return result.Error
	}
	return errXChatRemoteEventRejected
}

func (tc *TwitterConnector) Start(_ context.Context) error {
	return nil
}

func (tc *TwitterConnector) GetName() bridgev2.BridgeName {
	networkIcon := "mxc://maunium.net/HVHcnusJkQcpVcsVGZRELLCn"
	displayName := "Twitter"
	if tc.Config.X {
		displayName = "X"
		networkIcon = "mxc://maunium.net/kbYtMeRPvXehbHXZtvOnUcyu"
	}
	return bridgev2.BridgeName{
		DisplayName:      displayName,
		NetworkURL:       "https://x.com",
		NetworkIcon:      id.ContentURIString(networkIcon),
		NetworkID:        "twitter",
		BeeperBridgeType: "twitter",
		DefaultPort:      29327,
	}
}
