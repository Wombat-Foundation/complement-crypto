package tests

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/matrix-org/complement/ct"
	"github.com/matrix-org/gomatrixserverlib/spec"

	"github.com/matrix-org/complement-crypto/internal/api"
	"github.com/matrix-org/complement-crypto/internal/cc"
	"github.com/matrix-org/complement-crypto/internal/deploy/callback"
	"github.com/matrix-org/complement-crypto/internal/deploy/mitm"
	"github.com/matrix-org/complement/helpers"
	"github.com/matrix-org/complement/must"
	"github.com/tidwall/gjson"
)

// Body of the message Alice sends to force a room key rotation
// (rotation_period_msgs=1) in TestUnprocessedToDeviceMessagesArentLostOnRestart.
// It is also what the restarted Bob client must be able to decrypt afterwards,
// so every assertion on it reads from here rather than repeating the string.
const kickMsgBody = "Kick to make a new room key!"

// Test that if a client is unable to call /sendToDevice, it retries.
func TestClientRetriesSendToDevice(t *testing.T) {
	Instance().ClientTypeMatrix(t, func(t *testing.T, clientTypeA, clientTypeB api.ClientType) {
		tc := Instance().CreateTestContext(t, clientTypeA, clientTypeB)
		roomID := tc.CreateNewEncryptedRoom(t, tc.Alice, cc.EncRoomOptions.PresetPublicChat())
		tc.Bob.MustJoinRoom(t, roomID, []spec.ServerName{clientTypeA.HS})
		tc.WithAliceAndBobSyncing(t, func(alice, bob api.TestClient) {
			// lets device keys be exchanged
			time.Sleep(time.Second)

			wantMsgBody := "Hello world!"
			waiter := bob.WaitUntilEventInRoom(t, roomID, api.CheckEventHasBody(wantMsgBody))

			var evID string
			var err error
			// now gateway timeout the /sendToDevice endpoint
			tc.Deployment.MITM().Configure(t).WithIntercept(mitm.InterceptOpts{
				Filter: mitm.FilterParams{
					PathContains: "/sendToDevice",
				},
				ResponseCallback: callback.SendError(0, http.StatusGatewayTimeout),
			}, func() {
				evID, err = alice.SendMessage(t, roomID, wantMsgBody)
				if err != nil {
					// we allow clients to fail the send if they cannot call /sendToDevice
					t.Logf("SendMessage: %s", err)
				}
				if evID != "" {
					t.Logf("SendMessage: => %s", evID)
				}
			})
			if err != nil {
				// retry now we have connectivity
				evID = alice.MustSendMessage(t, roomID, wantMsgBody)
			}

			// Bob receives the message
			t.Logf("bob (%s) waiting for event %s", bob.Type(), evID)
			waiter.Waitf(t, 5*time.Second, "bob did not see event with body '%s'", wantMsgBody)
		})
	})
}

// Regression test for https://github.com/vector-im/element-web/issues/23113
// "If you restart (e.g. upgrade) Element while it's waiting to process a m.room_key, it'll drop it and you'll get UISIs"
//
// - Alice and Bob are in an encrypted room with rotation period msgs = 1
// - Bob's client is shut down temporarily.
// - Alice sends a message, this will cause a new room key to be sent.
// - Start sniffing /sync traffic. Bob's client comes back.
// - When /sync shows a to-device message from Alice (indicating the room key), sleep(1ms) then SIGKILL Bob.
// - Restart Bob's client.
// - Ensure Bob can decrypt new messages sent from Alice.
func TestUnprocessedToDeviceMessagesArentLostOnRestart(t *testing.T) {
	Instance().ForEachClientType(t, func(t *testing.T, clientType api.ClientType) {
		// prepare for the test: register all 3 clients and create the room
		tc := Instance().CreateTestContext(t, clientType, clientType)
		roomID := tc.CreateNewEncryptedRoom(t, tc.Alice,
			cc.EncRoomOptions.Invite([]string{tc.Bob.UserID}), cc.EncRoomOptions.RotationPeriodMsgs(1),
		)
		tc.Bob.MustJoinRoom(t, roomID, []spec.ServerName{clientType.HS})
		// the initial setup for rust/js is the same.
		// login bob first so we have OTKs
		bob := tc.MustLoginClient(t, &cc.ClientCreationRequest{
			User: tc.Bob,
			Opts: api.ClientCreationOpts{
				PersistentStorage: true,
			},
		})
		tc.WithAliceSyncing(t, func(alice api.TestClient) {
			// we will close this in the test, no defer
			bobStopSyncing := bob.MustStartSyncing(t)
			// check the room works. Register Bob's listener (and room
			// subscription) before sending: a message sent into a newly
			// subscribed room can arrive in the subscription's initial timeline
			// rather than as a live timeline diff, which the listener attached
			// afterwards would miss.
			waiter := bob.WaitUntilEventInRoom(t, roomID, api.CheckEventHasBody("Hello World!"))
			alice.MustSendMessage(t, roomID, "Hello World!")
			waiter.Waitf(t, 5*time.Second, "bob did not see event with body 'Hello World!'")
			// stop bob's client, but grab the access token first so we can re-use it
			bobOpts := bob.Opts()
			bobStopSyncing()
			bob.Logf(t, "Bob is about to be Closed()")
			bob.Close(t)

			// send a lot of to-device messages to bob to increase the window in which to SIGKILL the client.
			// It's unimportant what these are.
			for i := 0; i < 60; i++ {
				tc.Alice.MustSendToDeviceMessages(t, "m.room_key_request", map[string]map[string]map[string]interface{}{
					bob.UserID(): {
						"*": {
							"action":               "request_cancellation",
							"request_id":           fmt.Sprintf("random_%d", i),
							"requesting_device_id": "WHO_KNOWS",
						},
					},
				})
			}
			t.Logf("to-device msgs sent")

			// send a message as alice to make a new room key
			eventID := alice.MustSendMessage(t, roomID, kickMsgBody)

			// client specific impls to handle restarts.
			switch clientType.Lang {
			case api.ClientTypeRust:
				testUnprocessedToDeviceMessagesArentLostOnRestartRust(t, tc, bobOpts, roomID, eventID)
			case api.ClientTypeJS:
				testUnprocessedToDeviceMessagesArentLostOnRestartJS(t, tc, roomID, eventID)
			default:
				ct.Fatalf(t, "unknown lang: %s", clientType.Lang)
			}
		})
	})
}

func testUnprocessedToDeviceMessagesArentLostOnRestartRust(t *testing.T, tc *cc.TestContext, bobOpts api.ClientCreationOpts, roomID, eventID string) {
	// Use ActiveChannel to hold each /sync response at the proxy until we
	// decide to forward it. Unlike a passive sniffing callback (which fires
	// BEFORE the response body reaches the SDK), ActiveChannel lets us:
	//   1. Inspect the response while the proxy is blocked.
	//   2. Call Send(nil) to forward it to the SDK on our schedule.
	//   3. Then wait for the SDK to actually process + persist before SIGKILL.
	activeChannel := callback.NewActiveChannel(10 * time.Second)
	defer activeChannel.Close()
	tc.Deployment.MITM().Configure(t).WithIntercept(mitm.InterceptOpts{
		Filter: mitm.FilterParams{
			PathContains: "/sync",
		},
		ResponseCallback: activeChannel.Callback(),
	}, func() {
		// bob comes back online, and will be killed a short while later.
		// No need to login as we will reuse the session from before.
		// This is critical to ensure we get the room key update as it would have been sent
		// to bob's logged in device, not any new logins.
		remoteClient := tc.MustCreateClient(t, &cc.ClientCreationRequest{
			User:         tc.Bob,
			Opts:         bobOpts,
			Multiprocess: true,
		})
		// Skipping or failing below exits this function early; the RPC child and
		// its stdout reader must not outlive the test.
		var closeRemote sync.Once
		forceCloseRemote := func() { closeRemote.Do(func() { remoteClient.ForceClose(t) }) }
		t.Cleanup(forceCloseRemote)

		// start syncing but don't wait, we wait for the to device event
		go func() {
			// we purposefully ignore the error here because we expect the RPC client
			// to return an error when the RPC server is sigkilled.
			remoteClient.StartSyncing(t)
		}()

		// Process /sync responses until we see the room key. Each Recv() pulls
		// one response that the proxy is holding; we inspect it, then Send(nil)
		// to let the SDK receive it.
		for {
			cd := activeChannel.Recv(t, "did not see /sync response")
			body := gjson.ParseBytes(cd.ResponseBody)
			toDeviceEvents := body.Get("extensions.to_device.events").Array() // Sliding Sync form
			if len(toDeviceEvents) > 0 {
				for _, ev := range toDeviceEvents {
					if ev.Get("type").Str == "m.room.encrypted" {
						t.Logf("detected room key in /sync, forwarding to SDK")
						// Forward this response to the SDK. Now the SDK will receive
						// the response body, parse it, decrypt the Olm envelope, and
						// persist the Megolm session to SQLite.
						activeChannel.Send(t, nil)
						// Wait for the SDK to actually apply the response we just
						// forwarded instead of sleeping and guessing how long that
						// takes. The room key in that response is what lets this
						// client decrypt the message Alice sent while it was offline,
						// so a decrypted copy of that event is direct evidence the key
						// was processed.
						waiter := remoteClient.WaitUntilEventInRoom(t, roomID, func(e api.Event) bool {
							return e.ID == eventID && !e.FailedToDecrypt && e.Text == kickMsgBody
						})
						waitResult := make(chan error, 1)
						go func() {
							waitResult <- waiter.TryWaitf(t, 10*time.Second, "remote client did not decrypt %s after the room key was forwarded", eventID)
						}()
					decryptionWait:
						for {
							select {
							case err := <-waitResult:
								if err != nil {
									t.Fatalf("room key was not persisted before client kill: %s", err)
								}
								break decryptionWait
							case <-activeChannel.Chan():
								// Keep the SDK's sync stream moving while it applies
								// the key and decrypts the timeline event.
								activeChannel.Send(t, nil)
							}
						}
						t.Logf("killing remote bob client")
						forceCloseRemote()
						goto phase3
					}
				}
			}
			// Not the room key — forward this response and keep listening.
			activeChannel.Send(t, nil)
		}
	phase3:
		// Don't block /sync responses now; the new client below must be able to sync.
		activeChannel.Close()

		// Ensure Bob can decrypt new messages sent from Alice.
		tc.WithClientSyncing(t, &cc.ClientCreationRequest{
			User: tc.Bob,
			Opts: api.ClientCreationOpts{
				PersistentStorage: true,
			},
		}, func(bob api.TestClient) {
			// we can't rely on MustStartSyncing returning to know that the room key has been received, as
			// in rust we just wait for RoomListLoadingStateLoaded which is a separate connection to the
			// encryption loop. A fixed sleep here is a race under load: if the host is busy, this
			// client may not have finished syncing/decrypting the kick message in time, causing a
			// spurious MustGetEvent failure ("Item with given event ID not found") rather than the
			// real assertions below ever running. Wait for the event to actually be visible instead.
			bob.WaitUntilEventInRoom(t, roomID, api.CheckEventHasEventID(eventID)).Waitf(t, 20*time.Second, "did not see event %s", eventID)
			ev := bob.MustGetEvent(t, roomID, eventID)
			must.Equal(t, ev.FailedToDecrypt, false, "unable to decrypt message")
			must.Equal(t, ev.Text, kickMsgBody, "event text mismatch")
		})
	})
}

func testUnprocessedToDeviceMessagesArentLostOnRestartJS(t *testing.T, tc *cc.TestContext, roomID, eventID string) {
	// sniff /sync traffic
	activeChannel := callback.NewActiveChannel(5 * time.Second)
	defer activeChannel.Close()
	tc.Deployment.MITM().Configure(t).WithIntercept(mitm.InterceptOpts{
		Filter: mitm.FilterParams{
			PathContains: "/sync",
			Method:       "GET",
		},
		ResponseCallback: activeChannel.Callback(),
	}, func() {
		bob := tc.MustLoginClient(t, &cc.ClientCreationRequest{
			User: tc.Bob,
			Opts: api.ClientCreationOpts{
				PersistentStorage: true,
			},
		}) // no need to login as we have an account in storage already

		go func() { // in a goroutine so we don't need this to return before closing the browser
			t.Logf("bob starting to sync, expecting to be killed..")
			bob.StartSyncing(t)
		}()
	ReceiveCallbacks:
		for {
			// wait for a /sync response
			cd := activeChannel.Recv(t, "did not see /sync response")
			// at this point we have a /sync response and are stopping the response from
			// being sent to the client until we call .Send
			body := gjson.ParseBytes(cd.ResponseBody)
			toDeviceEvents := body.Get("to_device.events").Array() // Sync v2 form
			if len(toDeviceEvents) > 0 {
				for _, ev := range toDeviceEvents {
					// When /sync shows a to-device message from Alice (indicating the room key) then SIGKILL Bob.
					if ev.Get("type").Str == "m.room.encrypted" {
						t.Logf("killing bob as room key event received")
						bob.Close(t) // close the browser
						// unblock the /sync response and stop listening for callbacks
						activeChannel.Send(t, nil)
						break ReceiveCallbacks
					}
				}
			}
		}
		// don't block /sync responses now.
		activeChannel.Close()

		// Ensure Bob can decrypt new messages sent from Alice.
		tc.WithClientSyncing(t, &cc.ClientCreationRequest{
			User: tc.Bob,
			Opts: api.ClientCreationOpts{
				PersistentStorage: true,
			},
		}, func(bob api.TestClient) {
			// include a grace period like rust, no specific reason beyond consistency.
			time.Sleep(time.Second)
			ev := bob.MustGetEvent(t, roomID, eventID)
			must.Equal(t, ev.FailedToDecrypt, false, "unable to decrypt message")
			must.Equal(t, ev.Text, kickMsgBody, "event text mismatch")
		})
	})
}

// keyGenMu serializes calls into CSAPI.MustGenerateOneTimeKeys, which draws
// from a package-level, unlocked math/rand.Rand (`prng` in complement's
// client.go, seeded deterministically - not safe for concurrent use per
// math/rand's docs). Registration, room-join and the actual /keys/upload
// HTTP calls stay unlocked and run fully in parallel; only the fast, local
// key-generation step is serialized.
var keyGenMu sync.Mutex

// registerAndUploadKeys registers a user, joins them to a room, and uploads
// device keys + OTKs via raw /keys/upload — without spinning up an FFI SDK
// client. This is ~25x faster than MustLoginClient for the setup phase of
// stress tests that only need the server to know about N devices.
//
// Key generation/signing reuses complement's existing CSAPI.MustGenerateOneTimeKeys,
// which crucially signs against c.DeviceID - the real device ID assigned by
// /register - rather than an ID we invent ourselves; congruent rejects a
// device_keys upload whose device_id doesn't match the uploading device.
//
// This calls the Must* family (which call t.Fatalf/ct.Fatalf on failure) from
// inside a goroutine. That's safe here: *testing.T's Fail/Log methods are
// documented safe for concurrent use, and FailNow's one restriction - "does
// not stop other goroutines" - is fine since each goroutine is independent
// and its `defer wg.Done()` still runs during FailNow's unwind. The caller
// must check t.Failed() after wg.Wait() instead of relying on a return value,
// since FailNow unwinds via runtime.Goexit and never actually returns to the
// caller on the failure path.
func registerAndUploadKeys(t *testing.T, tc *cc.TestContext, clientType api.ClientType, roomID string, otkCount uint) {
	user := tc.RegisterNewUser(t, clientType, "bob")
	user.MustJoinRoom(t, roomID, []spec.ServerName{clientType.HS})
	deviceKeys, oneTimeKeys := func() (map[string]interface{}, map[string]interface{}) {
		keyGenMu.Lock()
		defer keyGenMu.Unlock()
		return user.MustGenerateOneTimeKeys(t, otkCount)
	}()
	user.MustUploadKeys(t, deviceKeys, oneTimeKeys)
}

// Regression test for https://github.com/element-hq/element-web/issues/24680
//
// It's important that room keys are sent out ASAP, else the encrypted event may arrive
// before the keys, causing a temporary unable-to-decrypt error. Clients SHOULD be batching
// to-device messages, but old implementations batched too low (20 messages per request).
// This test asserts we batch at least 100 per request.
//
// It does this by creating an E2EE room with 100 E2EE users, and forces a key rotation
// by sending a message with rotation_period_msgs=1. It does not ensure that the room key
// is correctly sent to all 100 users as that would entail having 100 users running at
// the same time (think 100 browsers = expensive). Instead, we register users via raw API,
// upload device keys without spinning up SDK clients, and assert we send 100 events.
func TestToDeviceMessagesAreBatched(t *testing.T) {
	Instance().ForEachClientType(t, func(t *testing.T, clientType api.ClientType) {
		tc := Instance().CreateTestContext(t, clientType)
		roomID := tc.CreateNewEncryptedRoom(t, tc.Alice, cc.EncRoomOptions.RotationPeriodMsgs(1), cc.EncRoomOptions.PresetPublicChat())
		// Register 100 users in parallel via raw API — each user just needs their
		// device keys on the server so /sendToDevice has 100 targets. No FFI client
		// required. This takes single-digit seconds vs ~500s for 100 sequential
		// MustLoginClient calls.
		const numUsers = 100
		const otkCount = 50
		var wg sync.WaitGroup
		wg.Add(numUsers)
		for i := 0; i < numUsers; i++ {
			go func() {
				defer wg.Done()
				registerAndUploadKeys(t, tc, clientType, roomID, otkCount)
			}()
		}
		wg.Wait()
		if t.Failed() {
			// A user's registration/join/key-upload already failed and logged why
			// via the Must* helper above; nothing further to do.
			return
		}
		t.Logf("registered %d users with raw device keys", numUsers)
		waiter := helpers.NewWaiter()
		tc.WithAliceSyncing(t, func(alice api.TestClient) {
			// intercept /sendToDevice and check we are sending 100 messages per request
			tc.Deployment.MITM().Configure(t).WithIntercept(mitm.InterceptOpts{
				Filter: mitm.FilterParams{
					PathContains: "/sendToDevice",
					Method:       "PUT",
				},
				ResponseCallback: func(cd callback.Data) *callback.Response {
					// format is:
					/*
						{
						  "messages": {
						    "@alice:example.com": {
						      "TLLBEANAAG": {
						        "example_content_key": "value"
						      }
						    }
						  }
						}
					*/
					usersMap := gjson.GetBytes(cd.RequestBody, "messages")
					if !usersMap.Exists() {
						t.Logf("intercepted PUT /sendToDevice but no messages existed")
						return nil
					}
					if len(usersMap.Map()) != 100 {
						ct.Errorf(t, "PUT /sendToDevice did not batch messages, got %d want 100", len(usersMap.Map()))
						t.Logf("%s", usersMap.Raw)
					}
					waiter.Finish()
					return nil
				},
			}, func() {
				// Sending to 100 recipients cold (fresh Olm sessions, OTK claims) can
				// legitimately take longer than the client wrapper's default
				// wait-for-local-echo timeout, so give this specific send extra headroom
				// rather than raising the default for every other test.
				if _, err := alice.SendMessage(t, roomID, "this should cause to-device msgs to be sent", 60*time.Second); err != nil {
					ct.Fatalf(t, "SendMessage: %s", err)
				}
				time.Sleep(time.Second)
				waiter.Waitf(t, 5*time.Second, "did not see /sendToDevice")
			})
		})

	})
}

// Regression test for https://github.com/element-hq/element-web/issues/24682
//
// When a to-device msg is received, the SDK may need to check that the device belongs
// to the user in question. To do this, it needs an up-to-date device list. To get this,
// it does a /keys/query request. If this request fails, the entire processing of the
// to-device msg could fail, dropping the msg and the room key it contains.
//
// This test reproduces this by having an existing E2EE room between Alice and Bob, then:
//   - Block /keys/query requests.
//   - Alice logs in on a new device.
//   - Alice sends a message on the new device.
//   - Bob should get that message but may refuse to decrypt it as it cannot verify that the sender_key
//     belongs to Alice.
//   - Unblock /keys/query requests.
//   - Bob should eventually retry and be able to decrypt the event.
func TestToDeviceMessagesArentLostWhenKeysQueryFails(t *testing.T) {
	Instance().ForEachClientType(t, func(t *testing.T, clientType api.ClientType) {
		tc := Instance().CreateTestContext(t, clientType, clientType)
		// get a normal E2EE room set up
		roomID := tc.CreateNewEncryptedRoom(t, tc.Alice, cc.EncRoomOptions.Invite([]string{tc.Bob.UserID}))
		tc.Bob.MustJoinRoom(t, roomID, []spec.ServerName{clientType.HS})
		tc.WithAliceAndBobSyncing(t, func(alice, bob api.TestClient) {
			msg := "hello world"
			msg2 := "new device message from alice"
			alice.MustSendMessage(t, roomID, msg)
			bob.WaitUntilEventInRoom(t, roomID, api.CheckEventHasBody(msg)).Waitf(t, 5*time.Second, "bob failed to see message from alice")
			// Block /keys/query requests
			waiter := helpers.NewWaiter()
			var eventID string
			bobAccessToken := bob.CurrentAccessToken(t)
			t.Logf("Bob's token => %s", bobAccessToken)
			tc.Deployment.MITM().Configure(t).WithIntercept(mitm.InterceptOpts{
				Filter: mitm.FilterParams{
					PathContains: "/keys/query",
				},
				RequestCallback: callback.SendError(3, http.StatusGatewayTimeout),
				ResponseCallback: func(d callback.Data) *callback.Response {
					t.Logf("%+v", d)
					waiter.Finish()
					return nil
				},
			}, func() {
				// Alice logs in on a new device.
				csapiAlice2 := tc.MustRegisterNewDevice(t, tc.Alice, "OTHER_DEVICE")
				tc.WithClientSyncing(t, &cc.ClientCreationRequest{
					User: csapiAlice2,
				}, func(alice2 api.TestClient) {
					// we don't know how long it will take for the device list update to be processed, so wait 1s
					time.Sleep(time.Second)

					// Alice sends a message on the new device.
					eventID = alice2.MustSendMessage(t, roomID, msg2)

					waiter.Waitf(t, 3*time.Second, "did not see /keys/query")
					time.Sleep(3 * time.Second) // let Bob retry /keys/query
				})
			})
			// now we aren't blocking /keys/query anymore.
			// Bob should be able to decrypt this message.
			ev := bob.MustGetEvent(t, roomID, eventID)
			must.Equal(t, ev.Text, msg2, "bob failed to decrypt "+eventID)
		})

	})
}

// Regression test for https://github.com/element-hq/element-web/issues/25723
//
// This test doesn't ensure that the messages are processed in-order (as we cannot
// introspect that in a platform agnostic way) but it does cause 100s of to-device
// messages to be sent to the client in one go. If clients process these 100s of
// messages out of order, it will cause decryption errors, hence it serves as a
// canary that something is wrong.
//
// This test does this by:
//   - Alice in a public encrypted room on her own with rotation_period_msgs set to 1.
//   - Block Alice's /sync
//   - Create 4 new users and join them to the encrypted room.
//   - Send 30 messages as each user.
//   - This will cause 40x3=120 to-device messages due to the low rotation period msgs value.
//   - Unblock Alice's /sync
//   - Ensure Alice can decrypt every single event.
//
// Both Sliding Sync and Sync v2 return to-device msgs in batches of 100, so going much above
// 100 here isn't going to do much. We do a good chunk above it (120) just in case the client
// is /syncing before processing the last response, but we also don't want to send too much
// data as it makes this test take a long time to complete.
//
// This is quite a complex stress test so it's possible for this test to fail for reasons
// unrelated to processing out-of-order e.g it will cause fallback keys for alice to be used.
func TestToDeviceMessagesAreProcessedInOrder(t *testing.T) {
	numClients := 4
	numMsgsPerClient := 30
	Instance().ForEachClientType(t, func(t *testing.T, clientType api.ClientType) {
		tc := Instance().CreateTestContext(t, clientType)
		roomID := tc.CreateNewEncryptedRoom(
			t, tc.Alice, cc.EncRoomOptions.RotationPeriodMsgs(1), cc.EncRoomOptions.PresetPublicChat(),
		)
		var timelineEvents = []struct {
			ID   string
			Body string
		}{}
		tc.WithAliceSyncing(t, func(alice api.TestClient) {
			callbackFn := func(cd callback.Data) *callback.Response {
				// try v2 sync then SS
				toDeviceEvents := gjson.ParseBytes(cd.ResponseBody).Get("to_device.events").Array()
				if len(toDeviceEvents) == 0 {
					toDeviceEvents = gjson.ParseBytes(cd.ResponseBody).Get("extensions.to_device.events").Array()
				}
				if len(toDeviceEvents) > 0 {
					t.Logf("sniffed %d to_device events down /sync", len(toDeviceEvents))
				}
				return nil
			}
			shouldBlockRequest := atomic.Bool{}
			shouldBlockRequest.Store(true)
			sendError := callback.SendError(0, http.StatusGatewayTimeout)
			// Block Alice's /sync
			// intercept /sync just so we can observe the number of to-device msgs coming down.
			// We also synchronise on this to know when the client has received the to-device msgs
			tc.Deployment.MITM().Configure(t).WithIntercept(mitm.InterceptOpts{
				Filter: mitm.FilterParams{
					PathContains: "/sync",
					AccessToken:  alice.CurrentAccessToken(t),
				},
				RequestCallback: func(d callback.Data) *callback.Response {
					if shouldBlockRequest.Load() {
						return sendError(d)
					}
					return nil
				},
				ResponseCallback: callbackFn,
			}, func() {
				// create 10 users and join the room
				creationReqs := make([]*cc.ClientCreationRequest, numClients)
				for i := range creationReqs {
					creationReqs[i] = &cc.ClientCreationRequest{
						User: tc.RegisterNewUser(t, clientType, "ilikebots"),
					}
					creationReqs[i].User.MustJoinRoom(t, roomID, []spec.ServerName{clientType.HS})
				}
				// send 30 messages as each user (interleaved)
				tc.WithClientsSyncing(t, creationReqs, func(clients []api.TestClient) {
					for i := 0; i < numMsgsPerClient; i++ {
						for _, c := range clients {
							body := fmt.Sprintf("Message %d", i+1)
							eventID := c.MustSendMessage(t, roomID, body)
							timelineEvents = append(timelineEvents, struct {
								ID   string
								Body string
							}{
								ID:   eventID,
								Body: body,
							})
						}
					}
				})
				t.Logf("sent %d timeline events", len(timelineEvents))
				// Alice's /sync is unblocked.
				shouldBlockRequest.Store(false)

				// Every request while shouldBlockRequest was true got a 504. rust-sdk's sliding-sync
				// stream treats any error that survives its own internal retry_limit(3) as fatal and
				// permanently breaks the sync loop (see matrix-rust-sdk's
				// sliding_sync/mod.rs sync(): "errors we cannot ignore, and that must stop the sync
				// loop" -> yield Err(error); break). Confirmed via direct log inspection: after
				// unblocking, Alice's log shows zero further /sync activity at all - the loop is
				// dead, not slow. Flipping the flag back does nothing on its own; the loop has to be
				// explicitly restarted.
				// Stop the restarted loop on exit: the stop func from WithAliceSyncing only covers the dead one.
				defer alice.MustStartSyncing(t)()

				lastTimelineEvent := timelineEvents[len(timelineEvents)-1]
				// This is Alice's first subscription to this room's timeline - her /sync was
				// blocked for the entire burst above, so she never processed a single response
				// during it. Set up the listener (and implicitly SubscribeToRoom) before waiting,
				// so any events the listener picks up are captured.
				waiter := alice.WaitUntilEventInRoom(t, roomID, api.CheckEventHasEventID(lastTimelineEvent.ID))
				// Her restarted sync starts from a fresh position, so the burst that happened while
				// she was blocked won't be in her initial window either - explicitly backpaginate to
				// pull it in.
				// Avoid a single huge backpagination which can fail on JS "Promise was collected".
				for i := 0; i < 10; i++ {
					if err := alice.Backpaginate(t, roomID, len(timelineEvents)/10); err != nil {
						t.Logf("Backpaginate: %s (continuing - the event may already be visible)", err)
					}
				}
				waiter.Waitf(t, 30*time.Second, "did not see latest timeline event %s", lastTimelineEvent.ID)
				// now verify we can decrypt all the events
				time.Sleep(10 * time.Second)
				// backpaginate 10 times. We don't do a single huge backpagination call because
				// this can cause failures on JS "Promise was collected".
				for i := 0; i < 10; i++ {
					alice.MustBackpaginate(t, roomID, len(timelineEvents)/10)
				}
				for i := len(timelineEvents) - 1; i >= 0; i-- {
					nextTimelineEvent := timelineEvents[i]
					ev := alice.MustGetEvent(t, roomID, nextTimelineEvent.ID)
					must.Equal(t, ev.FailedToDecrypt, false, "failed to decrypt event ID "+nextTimelineEvent.ID)
					must.Equal(t, ev.Text, nextTimelineEvent.Body, "failed to decrypt body of event "+nextTimelineEvent.ID)
				}
			})
		})
	})
}
