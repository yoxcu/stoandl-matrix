// Command stoandl-matrix is a stoandl extension that bridges a Matrix account to the Pebble watch:
// it surfaces messages (decrypting E2EE rooms) as watch notifications and sends canned replies back
// through the account. It speaks stoandl's stdio JSON-RPC extension protocol (see ../../docs/
// extensions.md); the Matrix side uses mautrix-go with the pure-Go goolm crypto backend.
//
// Build a static, musl-clean binary:  CGO_ENABLED=0 go build -tags goolm -o stoandl-matrix .
// (the goolm tag is REQUIRED — without it the build pulls in cgo libolm and isn't static.)
package main

import (
	"context"
	"sync/atomic"
)

func main() {
	ext := NewExt()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var client atomic.Pointer[MatrixClient]

	// Bring the Matrix session up off the protocol thread so a slow login/initial-sync doesn't block
	// stdin. Replies can't arrive before a notification (which needs a live session), so the brief
	// window where client is nil is safe.
	ext.OnInitialize = func() {
		ext.RegisterApp(previewAppUUID)
		go func() {
			cfg, err := parseConfig(ext.Config)
			if err != nil {
				ext.Log("config error: ", err)
				return
			}
			c := NewMatrixClient(ctx, ext, cfg)
			if err := c.Start(); err != nil {
				ext.Log("startup failed: ", err)
				return
			}
			client.Store(c)
			ext.Log("Matrix extension ready (notify=", cfg.notify, ")")
		}()
	}

	ext.OnReply = func(itemID, text string) {
		if c := client.Load(); c != nil {
			c.SendReply(itemID, text)
		}
	}
	ext.OnDismiss = func(itemID string) {
		if c := client.Load(); c != nil {
			c.Dismiss(itemID)
		}
	}
	ext.OnDisplayed = func(itemID string) {
		if c := client.Load(); c != nil {
			c.Viewed(itemID)
		}
	}
	ext.OnAction = func(itemID, action string) {
		if c := client.Load(); c != nil {
			c.OnAction(itemID, action)
		}
	}
	ext.OnAppMessage = func(uuid string, txn int, data map[string]any) {
		if uuid == previewAppUUID && appMessageInt(data, previewKeyType) == previewMsgReady {
			if c := client.Load(); c != nil {
				c.markPreviewReady(previewCapsFromMessage(data))
			}
		}
	}
	ext.OnWatchConnected = func() {
		ext.RegisterApp(previewAppUUID)
	}

	ext.Run("matrix", []string{"notify", "appmessage"}, nil, nil)
	cancel()
}
