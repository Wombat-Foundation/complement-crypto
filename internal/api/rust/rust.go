package rust

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/matrix-org/complement-crypto/internal/api/rust/matrix_sdk_ui"

	"github.com/matrix-org/complement-crypto/internal/api"
	"github.com/matrix-org/complement-crypto/internal/api/rust/matrix_sdk_base"
	"github.com/matrix-org/complement-crypto/internal/api/rust/matrix_sdk_ffi"
	"github.com/matrix-org/complement/ct"
	"github.com/matrix-org/complement/helpers"
	"github.com/matrix-org/complement/must"
	"golang.org/x/exp/slices"
)

// LogTarget is the name of the `target` we use in logToFile: it is in effect a fake "crate" that we tell the
// rust-sdk is producing the logs.
const LogTarget = "complement_crypto"

func DeleteOldLogs(prefix string) {
	// delete old log files
	files, _ := os.ReadDir("./logs")
	for _, f := range files {
		if strings.HasPrefix(f.Name(), prefix) {
			os.Remove(filepath.Join("./logs", f.Name()))
		}
	}
}

func SetupLogs(prefix string) {
	// log new files
	matrix_sdk_ffi.InitPlatform(matrix_sdk_ffi.TracingConfiguration{
		LogLevel:              matrix_sdk_ffi.LogLevelTrace,
		ExtraTargets:          []string{LogTarget},
		WriteToStdoutOrSystem: false,
		WriteToFiles: &matrix_sdk_ffi.TracingFileConfiguration{
			Path:       "./logs",
			FilePrefix: prefix,
		},
	}, false)
}

var zero uint32

const (
	CrossProcessStoreLocksHolderName = "CrossProcessStoreLocksHolderName"
)

// magic value for EnableCrossProcessRefreshLockProcessName which configures the FFI client
// according to iOS NSE.
const ProcessNameNSE string = "NSE"

type RustRoomInfo struct {
	stream      *matrix_sdk_ffi.TaskHandle
	room        *matrix_sdk_ffi.Room
	timeline    []*api.Event
	ui_timeline *matrix_sdk_ffi.Timeline
}

type RustClient struct {
	// A logging span specific to this client instance; name includes the user ID and device ID.
	FFISpan *matrix_sdk_ffi.Span

	FFIClient             *matrix_sdk_ffi.Client
	syncService           *matrix_sdk_ffi.SyncService
	roomsListener         *RoomsListener
	entriesController     *matrix_sdk_ffi.RoomListDynamicEntriesController
	entriesAdapters       *matrix_sdk_ffi.RoomListEntriesWithDynamicAdaptersResult
	allRooms              *matrix_sdk_ffi.RoomList
	rooms                 map[string]*RustRoomInfo
	roomsMu               *sync.RWMutex
	subMu                 *sync.Mutex
	subscribed            map[string]struct{}
	userID                string
	persistentStoragePath string
	opts                  api.ClientCreationOpts
	closed                *atomic.Bool

	// Session verification plumbing. Detached in Close so SDK callbacks cannot
	// call into a finished test: the delegate logs, and the state listener holds
	// its own reference, both of which fire on the SDK runtime.
	verificationController    *matrix_sdk_ffi.SessionVerificationController
	verificationStateListener *matrix_sdk_ffi.TaskHandle

	// for push notification tests (single/multi-process)
	notifClient *matrix_sdk_ffi.NotificationClient
}

// StorageDir is where this process keeps its SDK stores. Sharded runs number users
// independently, so two shards can both create @user-12-bob:hs1/NEW_DEVICE; each gets its
// own directory so neither inherits the other's state or deletes it at startup.
func StorageDir() string {
	if namespace := os.Getenv("COMPLEMENT_CRYPTO_NAMESPACE"); namespace != "" {
		return "rust_storage/" + namespace
	}
	return "rust_storage"
}

func NewRustClient(t ct.TestLike, opts api.ClientCreationOpts) (api.Client, error) {
	t.Logf("NewRustClient[%s][%s] creating...", opts.UserID, opts.DeviceID)

	span := matrix_sdk_ffi.NewSpan("rust.go", &zero, matrix_sdk_ffi.LogLevelInfo, LogTarget, fmt.Sprintf("CC[%s][%s]", opts.UserID, opts.DeviceID), nil)
	span.Enter()
	defer span.Exit()

	matrix_sdk_ffi.LogEvent("rust.go", &zero, matrix_sdk_ffi.LogLevelInfo, LogTarget+"::"+t.Name(), fmt.Sprintf("NewRustClient[%s][%s] creating...", opts.UserID, opts.DeviceID))
	slidingSyncVersion := matrix_sdk_ffi.SlidingSyncVersionBuilderNative
	clientSessionDelegate := NewMemoryClientSessionDelegate()
	ab := matrix_sdk_ffi.NewClientBuilder().
		HomeserverUrl(opts.BaseURL).
		SlidingSyncVersionBuilder(slidingSyncVersion).
		AutoEnableCrossSigning(true).
		SetSessionDelegate(clientSessionDelegate)
	xprocessName := opts.GetExtraOption(CrossProcessStoreLocksHolderName, "").(string)
	if xprocessName != "" {
		t.Logf("setting cross process store locks holder name=%s", xprocessName)
		ab = ab.CrossProcessLockConfig(matrix_sdk_ffi.CrossProcessLockConfigMultiProcess{xprocessName})
	}

	// @alice:hs1, FOOBAR => alice_hs1_FOOBAR
	username := strings.Replace(opts.UserID[1:], ":", "_", -1) + "_" + opts.DeviceID

	sessionPath := StorageDir() + "/" + username
	storeKey := []byte("my_secret_thirty-two_byte_string")
	ab = ab.SqliteStore(
		matrix_sdk_ffi.NewSqliteStoreBuilder(sessionPath, sessionPath).Key(&storeKey),
	)

	client, err := ab.Build()
	if err != nil {
		return nil, fmt.Errorf("ClientBuilder.Build failed: %s", err)
	}
	c := &RustClient{
		FFISpan:               span,
		userID:                opts.UserID,
		FFIClient:             client,
		roomsListener:         NewRoomsListener(),
		rooms:                 make(map[string]*RustRoomInfo),
		roomsMu:               &sync.RWMutex{},
		subMu:                 &sync.Mutex{},
		subscribed:            make(map[string]struct{}),
		opts:                  opts,
		persistentStoragePath: "./" + StorageDir() + "/" + username,
		closed:                &atomic.Bool{},
	}
	if opts.AccessToken != "" { // restore the session
		session := matrix_sdk_ffi.Session{
			AccessToken:        opts.AccessToken,
			UserId:             opts.UserID,
			DeviceId:           opts.DeviceID,
			HomeserverUrl:      opts.BaseURL,
			SlidingSyncVersion: matrix_sdk_ffi.SlidingSyncVersionNative,
		}
		if err := client.RestoreSession(session); err != nil {
			return nil, fmt.Errorf("RestoreSession: %s", err)
		}
		if xprocessName == ProcessNameNSE {
			clientSessionDelegate.SaveSessionInKeychain(session)
			t.Logf("configure NSE client with logged in user: %+v", session)
			// We purposefully don't SetDelegate as it appears to be unnecessary.
			notifClient, err := client.NotificationClient(matrix_sdk_ffi.NotificationProcessSetupMultipleProcesses{})
			if err != nil {
				return nil, fmt.Errorf("NotificationClient failed: %s", err)
			}
			c.notifClient = notifClient
		}
	}

	c.Logf(t, "NewRustClient[%s] created client storage=%v", opts.UserID, c.persistentStoragePath)
	return &api.LoggedClient{Client: c}, nil
}

func (c *RustClient) Opts() api.ClientCreationOpts {
	// add access token if we weren't made with it
	if c.opts.AccessToken == "" && c.FFIClient != nil {
		session, err := c.FFIClient.Session()
		if err == nil { // if we ain't logged in, we expect an error
			c.opts.AccessToken = session.AccessToken
		}
	}
	return c.opts
}

func (c *RustClient) GetNotification(t ct.TestLike, roomID, eventID string) (*api.Notification, error) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	if c.notifClient == nil {
		var err error
		c.Logf(t, "creating NotificationClient")
		c.notifClient, err = c.FFIClient.NotificationClient(matrix_sdk_ffi.NotificationProcessSetupSingleProcess{
			SyncService: c.syncService,
		})
		if err != nil {
			return nil, fmt.Errorf("GetNotification: failed to create NotificationClient: %s", err)
		}
	}
	notifStatus, err := c.notifClient.GetNotification(roomID, eventID)
	if err != nil {
		return nil, fmt.Errorf("GetNotification: %s", err)
	}

	// TODO: handle NotificationEventInvite
	var notifItem *matrix_sdk_ffi.NotificationItem = nil
	switch notifItemType := notifStatus.(type) {
	case matrix_sdk_ffi.NotificationStatusEvent:
		notifItem = &notifItemType.Item
	}
	if notifItem == nil {
		log.Panicf("GetNotification: unexpected notification status type %T", notifItem)
	}
	notifEvent := notifItem.Event.(matrix_sdk_ffi.NotificationEventTimeline)
	// TODO: handle notifications other than messages..
	evContent, err := notifEvent.Event.Content()
	if err != nil {
		return nil, fmt.Errorf("notifItem.Event.Content => %s", err)
	}
	msgLike := evContent.(matrix_sdk_ffi.TimelineEventContentMessageLike)
	failedToDecrypt := true
	body := ""
	switch msg := msgLike.Content.(type) {
	case matrix_sdk_ffi.MessageLikeEventContentRoomEncrypted:
		// failedToDecrypt = true
	case matrix_sdk_ffi.MessageLikeEventContentRoomMessage:
		failedToDecrypt = false
		switch msgType := msg.MessageType.(type) {
		case matrix_sdk_ffi.MessageTypeText:
			body = msgType.Content.Body
		}

	}
	n := api.Notification{
		Event: api.Event{
			ID:              notifEvent.Event.EventId(),
			Sender:          notifEvent.Event.SenderId(),
			Text:            body,
			FailedToDecrypt: failedToDecrypt,
		},
		HasMentions: notifItem.HasMention,
	}
	return &n, nil
}

func (c *RustClient) Login(t ct.TestLike, opts api.ClientCreationOpts) error {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	var deviceID *string
	if opts.DeviceID != "" {
		deviceID = &opts.DeviceID
	}
	// NewRustClient restores the session before returning when AccessToken is
	// supplied. Calling Login again on that client fails with
	// AlreadyInitializedError, which breaks persistent-storage restarts.
	if opts.AccessToken == "" {
		err := c.FFIClient.Login(opts.UserID, opts.Password, nil, deviceID)
		if err != nil {
			return fmt.Errorf("Client.Login failed: %s", err)
		}
	}
	// let the client upload device keys and one-time keys
	e := c.FFIClient.Encryption()
	e.WaitForE2eeInitializationTasks()
	e.Destroy()
	return nil
}

func (c *RustClient) CurrentAccessToken(t ct.TestLike) string {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	s, err := c.FFIClient.Session()
	if err != nil {
		ct.Fatalf(t, "error retrieving session: %s", err)
	}
	return s.AccessToken
}

// newSessionVerificationDelegate wires up the shared plumbing for a session
// verification flow: the container's send functions, the controller delegate,
// and the verification state listener (so Done stages carry VerificationState).
//
// Only one delegate exists per controller, so a client cannot listen for an
// incoming request and hold an outgoing request at the same time. isVerifiee
// selects the direction: the incoming side surfaces DidReceiveVerificationRequest
// as a stage, while the outgoing side ignores its own re-received request.
//
// The send functions intentionally mirror the FFI controller surface (ack /
// accept-request / start / approve / decline / cancel). There are no
// receiver-side "accept SAS" or "done" calls: the SDK auto-accepts the SAS and
// starts listening as soon as the request transitions (session_verification.rs),
// and emits DidFinish when it completes.
func (c *RustClient) newSessionVerificationDelegate(
	t ct.TestLike,
	svc *matrix_sdk_ffi.SessionVerificationController,
	vreq api.VerificationRequest,
	isVerifiee bool,
) (*api.VerificationContainer, chan api.VerificationStage, *SessionVerificationControllerDelegate) {
	// we need to support multiple transition stages firing at once
	ch := make(chan api.VerificationStage, 4)
	container := &api.VerificationContainer{
		Mutex: &sync.Mutex{},
		VReq:  vreq,
	}
	container.SendReady = func() {
		// The incoming request is only known once DidReceiveVerificationRequest
		// fires, so snapshot it under the lock rather than reading VReq directly.
		var senderUserID, txnID string
		container.Modify(func(cc *api.VerificationContainer) {
			senderUserID = cc.VReq.SenderUserID
			txnID = cc.VReq.TxnID
		})
		if err := svc.AcknowledgeVerificationRequest(senderUserID, txnID); err != nil {
			ct.Errorf(t, "failed to AcknowledgeVerificationRequest: %s", err)
			return
		}
		if err := svc.AcceptVerificationRequest(); err != nil {
			ct.Errorf(t, "failed to AcceptVerificationRequest: %s", err)
		}
	}
	container.SendStart = func(method string) {
		if method != "m.sas.v1" {
			ct.Errorf(t, "session verification Start: method chosen must be m.sas.v1")
			return
		}
		if err := svc.StartSasVerification(); err != nil {
			ct.Errorf(t, "failed to StartSasVerification: %s", err)
		}
	}
	container.SendApprove = func() {
		if err := svc.ApproveVerification(); err != nil {
			ct.Errorf(t, "failed to ApproveVerification: %s", err)
		}
	}
	container.SendDecline = func() {
		if err := svc.DeclineVerification(); err != nil {
			ct.Errorf(t, "failed to DeclineVerification: %s", err)
		}
	}
	container.SendCancel = func() {
		if err := svc.CancelVerification(); err != nil {
			ct.Errorf(t, "failed to CancelVerification: %s", err)
		}
	}
	container.SendTransition = func() {
		// no-op: the FFI auto-accepts the SAS when the request transitions.
	}
	container.SendDone = func() {
		// no-op: the FFI emits DidFinish when the SAS verification completes.
	}

	delegateImpl := &SessionVerificationControllerDelegate{
		t:          t,
		controller: svc,
		container:  container,
		ch:         ch,
		isVerifiee: isVerifiee,
	}
	c.verificationController = svc
	c.verificationStateListener = c.FFIClient.Encryption().VerificationStateListener(delegateImpl)
	var delegate matrix_sdk_ffi.SessionVerificationControllerDelegate = delegateImpl
	svc.SetDelegate(&delegate)
	return container, ch, delegateImpl
}

func (c *RustClient) ListenForVerificationRequests(t ct.TestLike) chan api.VerificationStage {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	svc, err := c.FFIClient.GetSessionVerificationController()
	if err != nil {
		ct.Fatalf(t, "GetSessionVerificationController: %s", err)
	}
	_, ch, _ := c.newSessionVerificationDelegate(t, svc, api.VerificationRequest{
		ReceiverUserID:   c.userID,
		ReceiverDeviceID: c.opts.DeviceID,
	}, true)
	return ch
}

func (c *RustClient) RequestOwnUserVerification(t ct.TestLike) chan api.VerificationStage {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	svc, err := c.FFIClient.GetSessionVerificationController()
	if err != nil {
		ct.Fatalf(t, "GetSessionVerificationController: %s", err)
	}
	container, ch, _ := c.newSessionVerificationDelegate(t, svc, api.VerificationRequest{
		SenderUserID:   c.userID,
		SenderDeviceID: c.opts.DeviceID,
		ReceiverUserID: c.userID,
		TxnID:          "unknown",
	}, false)
	if err = svc.RequestDeviceVerification(); err != nil {
		ct.Fatalf(t, "RequestDeviceVerification: %s", err)
	}
	ch <- api.NewVerificationStageRequested(container)
	return ch
}

func (c *RustClient) DeletePersistentStorage(t ct.TestLike) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	if c.persistentStoragePath != "" {
		err := os.RemoveAll(c.persistentStoragePath)
		if err != nil {
			ct.Fatalf(t, "DeletePersistentStorage: %s", err)
		}
	}
}
func (c *RustClient) ForceClose(t ct.TestLike) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	ct.Fatalf(t, "Cannot force close a rust client, use an RPC client instead.")
}

func (c *RustClient) Close(t ct.TestLike) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	c.closed.Store(true)
	c.roomsMu.Lock()
	for _, rri := range c.rooms {
		if rri.stream != nil {
			// ensure we don't see AddTimelineListener callbacks as they can cause panics
			// if we t.Logf after t has passed/failed.
			rri.stream.Cancel()
		}
	}
	c.roomsMu.Unlock()
	if c.entriesController != nil {
		c.entriesController.Destroy()
		c.entriesController = nil
	}
	if c.entriesAdapters != nil {
		c.entriesAdapters.Destroy()
		c.entriesAdapters = nil
	}
	// Detach verification before destroying the client: the delegate logs, and a
	// late DidFinish/DidCancel/DidFail would otherwise panic by logging after the
	// test has completed. The state listener holds its own delegate reference, so
	// cancel it too.
	if c.verificationController != nil {
		c.verificationController.SetDelegate(nil)
		c.verificationController = nil
	}
	if c.verificationStateListener != nil {
		c.verificationStateListener.Cancel()
		c.verificationStateListener = nil
	}
	c.FFIClient.Destroy()
	c.FFIClient = nil
	if c.notifClient != nil {
		c.notifClient.Destroy()
	}
}

func (c *RustClient) GetEvent(t ct.TestLike, roomID, eventID string) (*api.Event, error) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	_, ui_timeline := c.findRoom(t, roomID)
	timelineItem, err := ui_timeline.GetEventTimelineItemByEventId(eventID)
	if err != nil {
		return nil, fmt.Errorf("failed to GetEventTimelineItemByEventId(%s): %s", eventID, err)
	}
	ev := eventTimelineItemToEvent(timelineItem)
	if ev == nil {
		return nil, fmt.Errorf("found timeline item %s but failed to convert it to an Event", eventID)
	}
	return ev, nil
}

func (c *RustClient) GetEventShield(t ct.TestLike, roomID, eventID string) (*api.EventShield, error) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	_, uiTimeline := c.findRoom(t, roomID)
	timelineItem, err := uiTimeline.GetEventTimelineItemByEventId(eventID)
	if err != nil {
		return nil, fmt.Errorf("failed to GetEventTimelineItemByEventId(%s): %s", eventID, err)
	}
	shieldState := timelineItem.LazyProvider.GetShields(false)

	codeToString := func(code matrix_sdk_ui.TimelineEventShieldStateCode) api.EventShieldCode {
		var result api.EventShieldCode
		switch code {
		case matrix_sdk_ui.TimelineEventShieldStateCodeAuthenticityNotGuaranteed:
			result = api.EventShieldCodeAuthenticityNotGuaranteed
		case matrix_sdk_ui.TimelineEventShieldStateCodeUnknownDevice:
			result = api.EventShieldCodeUnknownDevice
		case matrix_sdk_ui.TimelineEventShieldStateCodeUnsignedDevice:
			result = api.EventShieldCodeUnsignedDevice
		case matrix_sdk_ui.TimelineEventShieldStateCodeUnverifiedIdentity:
			result = api.EventShieldCodeUnverifiedIdentity
		case matrix_sdk_ui.TimelineEventShieldStateCodeSentInClear:
			result = api.EventShieldCodeSentInClear
		case matrix_sdk_ui.TimelineEventShieldStateCodeVerificationViolation:
			result = api.EventShieldCodeVerificationViolation
		case matrix_sdk_ui.TimelineEventShieldStateCodeMismatchedSender:
			result = api.EventShieldCodeMismatchedSender
		default:
			log.Panicf("Unknown shield code %d", code)
		}
		return result
	}

	var eventShield *api.EventShield

	switch shieldState := shieldState.(type) {
	case matrix_sdk_ffi.ShieldStateNone:
		// no-op

	case matrix_sdk_ffi.ShieldStateGrey:
		eventShield = &api.EventShield{
			Colour: api.EventShieldColourGrey,
			Code:   codeToString(shieldState.Code),
		}

	case matrix_sdk_ffi.ShieldStateRed:
		eventShield = &api.EventShield{
			Colour: api.EventShieldColourRed,
			Code:   codeToString(shieldState.Code),
		}

	}
	return eventShield, nil
}

// StartSyncing to begin syncing from sync v2 / sliding sync.
// Tests should call stopSyncing() at the end of the test.
func (c *RustClient) StartSyncing(t ct.TestLike) (stopSyncing func(), err error) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	// It's critical that we destroy the sync_service_builder object before we return.
	// You might be tempted to chain this function call e.g FFIClient.SyncService().Finish()
	// but if you do that, the builder is never destroyed. If that happens, the builder will
	// eventually be destroyed by Go finialisers running, but at that point we may not have
	// a tokio runtime running anymore. This will then cause a panic with something to the effect of:
	//  > thread '<unnamed>' panicked at 'there is no reactor running, must be called from the context of a Tokio 1.x runtime'
	// where the stack trace doesn't hit any test code, but does start at a `free_` function.
	sb := c.FFIClient.SyncService()
	defer sb.Destroy()
	sb = sb.WithParentSpan(c.FFISpan)
	syncService, err := sb.Finish()
	if err != nil {
		return nil, fmt.Errorf("[%s]failed to make sync service: %s", c.userID, err)
	}
	rls := syncService.RoomListService()
	roomList, err := rls.AllRooms()
	if err != nil {
		return nil, fmt.Errorf("[%s]failed to call SyncService.RoomListService.AllRooms: %s", c.userID, err)
	}
	must.NotEqual(t, roomList, nil, "AllRooms room list must not be nil")
	genericListener := newGenericStateListener[matrix_sdk_ffi.RoomListLoadingState]()
	result, err := roomList.LoadingState(genericListener)
	if err != nil {
		return nil, fmt.Errorf("[%s]failed to call RoomList.LoadingState: %s", c.userID, err)
	}
	go syncService.Start()
	c.allRooms = roomList
	c.syncService = syncService
	// track new rooms when they are made
	allRoomsListener := newGenericStateListener[[]matrix_sdk_ffi.RoomListEntriesUpdate]()
	go func() {
		var allRooms DynamicSlice[*matrix_sdk_ffi.Room]
		for !allRoomsListener.isClosed.Load() {
			updates := <-allRoomsListener.ch
			var newEntries []*matrix_sdk_ffi.Room
			for _, update := range updates {
				switch x := update.(type) {
				case matrix_sdk_ffi.RoomListEntriesUpdateAppend:
					allRooms.Append(x.Values...)
					newEntries = append(newEntries, x.Values...)
				case matrix_sdk_ffi.RoomListEntriesUpdateInsert:
					allRooms.Insert(int(x.Index), x.Value)
					newEntries = append(newEntries, x.Value)
				case matrix_sdk_ffi.RoomListEntriesUpdatePushBack:
					allRooms.PushBack(x.Value)
					newEntries = append(newEntries, x.Value)
				case matrix_sdk_ffi.RoomListEntriesUpdatePushFront:
					allRooms.PushFront(x.Value)
					newEntries = append(newEntries, x.Value)
				case matrix_sdk_ffi.RoomListEntriesUpdateSet:
					allRooms.Set(int(x.Index), x.Value)
					newEntries = append(newEntries, x.Value)
				case matrix_sdk_ffi.RoomListEntriesUpdateClear:
					allRooms.Clear()
				case matrix_sdk_ffi.RoomListEntriesUpdatePopBack:
					allRooms.PopBack()
				case matrix_sdk_ffi.RoomListEntriesUpdatePopFront:
					allRooms.PopFront()
				case matrix_sdk_ffi.RoomListEntriesUpdateRemove:
					allRooms.Remove(int(x.Index))
				case matrix_sdk_ffi.RoomListEntriesUpdateReset:
					allRooms.Reset(x.Values)
					newEntries = append(newEntries, x.Values...)
				case matrix_sdk_ffi.RoomListEntriesUpdateTruncate:
					allRooms.Truncate(int(x.Length))
				default:
					c.Logf(t, "unhandled all rooms update: %+v", update)
				}
			}
			// inform anything waiting on this room that it exists
			for _, room := range newEntries {
				c.roomsListener.BroadcastUpdateForRoom(room.Id())
			}
		}
	}()
	entriesAdapters := c.allRooms.EntriesWithDynamicAdapters(1000, allRoomsListener)
	entriesController := entriesAdapters.Controller()
	entriesController.SetFilter(matrix_sdk_ffi.RoomListEntriesDynamicFilterKindNonLeft{})
	c.entriesController = entriesController
	c.entriesAdapters = entriesAdapters

	isSyncing := false

	for !isSyncing {
		select {
		case <-time.After(5 * time.Second):
			return nil, fmt.Errorf("[%s](rust) timed out after 5s StartSyncing", c.userID)
		case state := <-genericListener.ch:
			switch state.(type) {
			case matrix_sdk_ffi.RoomListLoadingStateLoaded:
				isSyncing = true
			case matrix_sdk_ffi.RoomListLoadingStateNotLoaded:
				isSyncing = false
			}
		}
	}
	genericListener.Close()

	result.StateStream.Cancel()

	return func() {
		t.Logf("%s: Stopping sync service", c.userID)
		// we need to destroy all of these as they have been allocated Rust side.
		// If we don't, then the Go GC will eventually call Destroy for us, but
		// by this point there will be no tokio runtime running, which will then
		// cause a panic (as cleanup code triggered by Destroy calls async functions)
		roomList.Destroy()
		rls.Destroy()
		syncService.Stop()
		syncService.Destroy()
	}, nil
}

// SubscribeToRoom sets up a subscription to the given room, on SDKs that use sliding sync. (On SDKs that
// use regular sync, this is a no-op.)
//
// StartSyncing must have been called before this function.
func (c *RustClient) SubscribeToRoom(t ct.TestLike, roomID string) error {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	if c.syncService == nil {
		return fmt.Errorf("cannot subscribe to room %s: StartSyncing not yet called", roomID)
	}
	c.subMu.Lock()
	defer c.subMu.Unlock()
	c.subscribed[roomID] = struct{}{}
	roomIDs := make([]string, 0, len(c.subscribed))
	for id := range c.subscribed {
		roomIDs = append(roomIDs, id)
	}
	sort.Strings(roomIDs)

	// SetRoomSubscriptions replaces the whole subscription set, so always send
	// the cumulative set of rooms requested by this client. Keep the mutex held
	// through the SDK call so concurrent callers cannot apply an older snapshot
	// after a newer one. On failure, retain the requested room so a later call
	// retries the complete desired set.
	err := c.syncService.RoomListService().SetRoomSubscriptions(roomIDs)
	if err != nil {
		return fmt.Errorf("cannot set subscriptions (adding %s): %s", roomID, err)
	}
	return nil
}

// IsRoomEncrypted returns true if the room is encrypted. May return an error e.g if you
// provide a bogus room ID.
func (c *RustClient) IsRoomEncrypted(t ct.TestLike, roomID string) (bool, error) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	r, _ := c.findRoom(t, roomID)
	if r == nil {
		rooms := c.FFIClient.Rooms()
		return false, fmt.Errorf("failed to find room %s, got %d rooms", roomID, len(rooms))
	}
	encryptionState, err := r.LatestEncryptionState()
	if err != nil {
		err = fmt.Errorf("IsRoomEncrypted(rust): %s", err)
		return false, err
	}
	return encryptionState == matrix_sdk_base.EncryptionStateEncrypted, nil
}

func (c *RustClient) BackupKeys(t ct.TestLike) (recoveryKey string, err error) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	genericListener := newGenericStateListener[matrix_sdk_ffi.EnableRecoveryProgress]()
	var listener matrix_sdk_ffi.EnableRecoveryProgressListener = genericListener
	e := c.FFIClient.Encryption()
	defer e.Destroy()
	recoveryKey, err = e.EnableRecovery(true, nil, listener)
	if err != nil {
		return "", fmt.Errorf("EnableRecovery: %s", err)
	}
	var lastState string
	for !genericListener.isClosed.Load() {
		select {
		case s := <-genericListener.ch:
			switch x := s.(type) {
			case matrix_sdk_ffi.EnableRecoveryProgressCreatingBackup:
				t.Logf("MustBackupKeys: state=CreatingBackup")
				lastState = "CreatingBackup"
			case matrix_sdk_ffi.EnableRecoveryProgressBackingUp:
				t.Logf("MustBackupKeys: state=BackingUp %v/%v", x.BackedUpCount, x.TotalCount)
				lastState = fmt.Sprintf("BackingUp %v/%v", x.BackedUpCount, x.TotalCount)
			case matrix_sdk_ffi.EnableRecoveryProgressCreatingRecoveryKey:
				t.Logf("MustBackupKeys: state=CreatingRecoveryKey")
				lastState = "CreatingRecoveryKey"
			case matrix_sdk_ffi.EnableRecoveryProgressDone:
				t.Logf("MustBackupKeys: state=Done")
				lastState = "Done"
				genericListener.Close() // break the loop
			}
		case <-time.After(5 * time.Second):
			return "", fmt.Errorf("timed out enabling backup keys: last state: %s", lastState)
		}
	}
	return recoveryKey, nil
}

func (c *RustClient) LoadBackup(t ct.TestLike, recoveryKey string) error {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	e := c.FFIClient.Encryption()
	defer e.Destroy()
	return e.Recover(recoveryKey)
}

func (c *RustClient) WaitUntilEventInRoom(t ct.TestLike, roomID string, checker func(api.Event) bool) api.Waiter {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	c.ensureListening(t, roomID)
	return &timelineWaiter{
		roomID:  roomID,
		checker: checker,
		client:  c,
	}
}

func (c *RustClient) Type() api.ClientTypeLang {
	return api.ClientTypeRust
}

func (c *RustClient) SendMessage(t ct.TestLike, roomID, text string, timeout ...time.Duration) (eventID string, err error) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	waitFor := 11 * time.Second
	if len(timeout) > 0 {
		waitFor = timeout[0]
	}
	var isChannelClosed atomic.Bool
	ch := make(chan bool)
	// we need a timeline listener before we can send messages, AND that listener must be attached to the
	// same *Room you call .Send on :S
	c.ensureListening(t, roomID)
	r, timeline := c.findRoom(t, roomID)
	cancel := c.roomsListener.AddListener(func(broadcastRoomID string) bool {
		if roomID != broadcastRoomID {
			return false
		}
		info := c.rooms[roomID]
		if info == nil {
			return false
		}
		for _, ev := range info.timeline {
			if ev == nil {
				continue
			}
			if ev.Text == text && ev.Sender == c.userID && ev.ID != "" {
				// if we haven't seen this event yet, assign the return arg and signal that
				// the function should unblock. It's important to only close the channel once
				// else this will panic on the 2nd call.
				if eventID == "" {
					eventID = ev.ID
					if isChannelClosed.CompareAndSwap(false, true) {
						close(ch)
					}
				}
			}
		}
		return false
	})
	defer cancel()
	if r == nil {
		err = fmt.Errorf("SendMessage(rust) %s: failed to find room %s", c.userID, roomID)
		return
	}
	if timeline == nil {
		err = fmt.Errorf("SendMessage(rust) %s: failed to get timeline %s", c.userID, roomID)
		return
	}
	timeline.Send(matrix_sdk_ffi.MessageEventContentFromHtml(text, text))
	select {
	case <-time.After(waitFor):
		err = fmt.Errorf("SendMessage(rust) %s: timed out after %s", c.userID, waitFor)
		return
	case <-ch:
		return
	}
}

func (c *RustClient) InviteUser(t ct.TestLike, roomID, userID string) error {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()
	t.Helper()
	r, _ := c.findRoom(t, roomID)
	if err := r.InviteUserById(userID); err != nil {
		return err
	}
	// STOPGAP for rust-sdk#3622: the crypto layer only learns about the invitee
	// from a processed /sync, not from the /invite call itself. With /sync held
	// (TestDelayedInviteResponse) a message sent now is encrypted without the
	// invitee's device and the room key is never shared. Unlike the JS client,
	// which updates crypto membership directly, there is no FFI call to do that,
	// so wait for the held /sync to be processed. This means the Rust variant no
	// longer covers the send-before-sync race. Remove once the SDK exposes a
	// forced member refresh that also updates recipient tracking.
	deadline := time.Now().Add(10 * time.Second)
	for {
		member, err := r.Member(userID)
		if err == nil {
			_, isInvite := member.Membership.(matrix_sdk_ffi.MembershipStateInvite)
			_, isJoin := member.Membership.(matrix_sdk_ffi.MembershipStateJoin)
			if isInvite || isJoin {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("invited %s to %s but the SDK never saw them as a member (last err: %v)", userID, roomID, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (c *RustClient) Backpaginate(t ct.TestLike, roomID string, count int) error {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()

	t.Helper()
	_, timeline := c.findRoom(t, roomID)
	if timeline == nil {
		return fmt.Errorf("Backpaginate: cannot find timeline for room %s", roomID)
	}
	_, err := timeline.PaginateBackwards(uint16(count))
	if err != nil {
		return fmt.Errorf("cannot PaginateBackwards in %s: %s", roomID, err)
	}
	return nil
}

func (c *RustClient) UserID() string {
	return c.userID
}

func (c *RustClient) findRoomInCache(roomID string) (*matrix_sdk_ffi.Room, *matrix_sdk_ffi.Timeline) {
	c.roomsMu.RLock()
	defer c.roomsMu.RUnlock()
	// do we have a reference to it already?
	roomInfo := c.rooms[roomID]
	if roomInfo != nil {
		return roomInfo.room, roomInfo.ui_timeline
	}
	return nil, nil
}

// findRoom tries to find the room in the FFI client. Has a cache of already found rooms to ensure
// the same pointer is always returned for the same room.
func (c *RustClient) findRoom(t ct.TestLike, roomID string) (*matrix_sdk_ffi.Room, *matrix_sdk_ffi.Timeline) {
	t.Helper()
	room, ui_timeline := c.findRoomInCache(roomID)
	if room != nil {
		return room, ui_timeline
	}
	// try to find it in all_rooms
	if c.allRooms != nil {
		room, err := c.allRooms.Room(roomID)
		if err != nil {
			c.Logf(t, "allRooms.Room(%s) err: %s", roomID, err)
		} else if room != nil {
			c.roomsMu.Lock()
			ui_timeline := mustGetTimeline(t, room)
			c.rooms[roomID] = &RustRoomInfo{
				room:        room,
				ui_timeline: ui_timeline,
			}
			c.roomsMu.Unlock()
			return room, ui_timeline
		}
	}
	// try to find it from FFI
	rooms := c.FFIClient.Rooms()
	for i, r := range rooms {
		rid := r.Id()
		// ensure we only store rooms once
		_, exists := c.rooms[rid]
		if !exists {
			c.roomsMu.Lock()
			room := rooms[i]
			ui_timeline := mustGetTimeline(t, room)
			c.rooms[rid] = &RustRoomInfo{
				room:        room,
				ui_timeline: ui_timeline,
			}
			c.roomsMu.Unlock()
		}
		if r.Id() == roomID {
			return c.rooms[rid].room, c.rooms[rid].ui_timeline
		}
	}
	// we really don't know about this room yet
	return nil, nil
}

func (c *RustClient) Logf(t ct.TestLike, format string, args ...interface{}) {
	t.Helper()
	c.logToFile(t, format, args...)
	if !c.closed.Load() {
		t.Logf(format, args...)
	}
}

func (c *RustClient) logToFile(t ct.TestLike, format string, args ...interface{}) {
	c.FFISpan.Enter()
	defer c.FFISpan.Exit()
	matrix_sdk_ffi.LogEvent("rust.go", &zero, matrix_sdk_ffi.LogLevelInfo, LogTarget+"::"+t.Name(), fmt.Sprintf(format, args...))
}

func (c *RustClient) ensureListening(t ct.TestLike, roomID string) {
	t.Helper()
	r, ui_timeline := c.findRoom(t, roomID)
	if r == nil {
		// we allow the room to not exist yet. If this happens, wait until we see the room before continuing
		c.roomsListener.AddListener(func(broadcastRoomID string) bool {
			if broadcastRoomID != roomID {
				return false
			}
			if room, _ := c.findRoom(t, roomID); room != nil {
				// Do this asynchronously because adding a timeline listener is done synchronously
				// which will cause "signal arrived during cgo execution" if it happens within
				// this rooms listener callback.
				go func() {
					c.ensureListening(t, roomID) // this should work now
				}()
				return true
			}
			return false
		})
		return
	}

	must.NotEqual(t, r, nil, fmt.Sprintf("room %s does not exist", roomID))
	must.NotEqual(t, ui_timeline, nil, fmt.Sprintf("ui_timeline for room %s does not exist", roomID))

	info := c.rooms[roomID]
	if info != nil && info.stream != nil {
		return
	}

	// Without an explicit room subscription, the sliding sync `pos` for this room
	// only ever advances via whatever small timeline_limit the "all rooms" list
	// uses for previews (e.g. 1-10). That's fine when events trickle in one at a
	// time, but under concurrent load a burst of room state (joins, membership
	// changes) plus messages can exceed that window in a single poll; the server
	// correctly reports `limited: true` with a `prev_batch` pointing before the
	// gap, but nothing here ever triggers backpagination to close it, so a
	// message that fell into the truncated portion is silently never delivered.
	// Subscribing before we start consuming the timeline requests a much larger
	// window (SDK default: 20) on every subsequent poll for this room, giving
	// real headroom so this doesn't happen in the first place - this mirrors
	// what a real client does when a room is actually open/visible.
	if err := c.SubscribeToRoom(t, roomID); err != nil {
		c.Logf(t, "[%s]ensureListening[%s] failed to subscribe to room: %s", c.userID, roomID, err)
	}

	c.Logf(t, "[%s]AddTimelineListener[%s]", c.userID, roomID)
	// we need a timeline listener before we can send messages. Ensure we insert the initial
	// set of items prior to handling updates. If we don't wait, we risk the listener firing
	// _before_ we have set the initial entries in the timeline. This would cause a lost update
	// as setting the initial entries clears the timeline, which can then result in test flakes.
	waiter := helpers.NewWaiter()
	c.rooms[roomID].timeline = make([]*api.Event, 0)

	result := ui_timeline.AddListener(&timelineListener{fn: func(diff []matrix_sdk_ffi.TimelineDiff) {
		defer waiter.Finish()
		timeline := c.rooms[roomID].timeline
		var newEvents []*api.Event
		c.Logf(t, "[%s]AddTimelineListener[%s] TimelineDiff len=%d", c.userID, roomID, len(diff))
		for _, d := range diff {
			switch x := d.(type) {
			case matrix_sdk_ffi.TimelineDiffInsert:
				i := int(x.Index)
				if i >= len(timeline) {
					t.Logf("TimelineListener[%s] INSERT %d out of bounds of events timeline of size %d", roomID, i, len(timeline))
					if i == len(timeline) {
						t.Logf("TimelineListener[%s] treating as append", roomID)
						timeline = append(timeline, timelineItemToEvent(x.Value))
						newEvents = append(newEvents, timeline[i])
					}
					continue
				}
				timeline = slices.Insert(timeline, i, timelineItemToEvent(x.Value))
				c.logToFile(t, "[%s]_______ INSERT %+v", c.userID, timeline[i])
				newEvents = append(newEvents, timeline[i])
			case matrix_sdk_ffi.TimelineDiffRemove:
				i := int(x.Index)
				if i >= len(timeline) {
					t.Logf("TimelineListener[%s] REMOVE %d out of bounds of events timeline of size %d", roomID, i, len(timeline))
					continue
				}
				timeline = slices.Delete(timeline, i, i+1)
			case matrix_sdk_ffi.TimelineDiffAppend:
				for _, item := range x.Values {
					ev := timelineItemToEvent(item)
					timeline = append(timeline, ev)
					c.logToFile(t, "[%s]_______ APPEND %+v", c.userID, ev)
					newEvents = append(newEvents, ev)
				}
			case matrix_sdk_ffi.TimelineDiffReset:
				timeline = make([]*api.Event, len(x.Values))
				for i, item := range x.Values {
					ev := timelineItemToEvent(item)
					timeline[i] = ev
					c.logToFile(t, "[%s]_______ RESET %+v", c.userID, ev)
					newEvents = append(newEvents, ev)
				}
			case matrix_sdk_ffi.TimelineDiffPushBack: // append but 1 element
				ev := timelineItemToEvent(x.Value)
				timeline = append(timeline, ev)
				c.logToFile(t, "[%s]_______ PUSH BACK %+v", c.userID, ev)
				newEvents = append(newEvents, ev)
			case matrix_sdk_ffi.TimelineDiffSet:
				ev := timelineItemToEvent(x.Value)
				i := int(x.Index)
				if i > len(timeline) { // allow appends, hence > not >=
					t.Logf("TimelineListener[%s] SET %d out of bounds of events timeline of size %d", roomID, i, len(timeline))
					continue
				} else if i < len(timeline) {
					timeline[i] = ev
				} else if i == len(timeline) {
					timeline = append(timeline, ev)
				}
				c.logToFile(t, "[%s]_______ SET %+v", c.userID, ev)
				newEvents = append(newEvents, ev)
			case matrix_sdk_ffi.TimelineDiffPushFront:
				ev := timelineItemToEvent(x.Value)
				timeline = slices.Insert(timeline, 0, ev)
				newEvents = append(newEvents, ev)
			case matrix_sdk_ffi.TimelineDiffClear:
				timeline = make([]*api.Event, 0)
				c.logToFile(t, "[%s]_______ CLEAR", c.userID)
			case matrix_sdk_ffi.TimelineDiffPopFront:
				if len(timeline) > 0 {
					timeline = slices.Delete(timeline, 0, 1)
				}
			case matrix_sdk_ffi.TimelineDiffPopBack:
				if len(timeline) > 0 {
					timeline = slices.Delete(timeline, len(timeline)-1, len(timeline))
				}
			case matrix_sdk_ffi.TimelineDiffTruncate:
				n := int(x.Length)
				if n < len(timeline) {
					timeline = timeline[:n]
				}
			default:
				t.Logf("Unhandled TimelineDiff change %v", d)
			}
		}
		c.rooms[roomID].timeline = timeline
		c.roomsListener.BroadcastUpdateForRoom(roomID)
		for _, e := range newEvents {
			c.Logf(t, "[%s]TimelineDiff change: %+v", c.userID, e)
		}
	}})
	c.rooms[roomID].stream = result
	c.Logf(t, "[%s]AddTimelineListener[%s] set up", c.userID, roomID)
	waiter.Waitf(t, 5*time.Second, "timed out waiting for Timeline.AddListener to return")

}

type timelineWaiter struct {
	roomID  string
	checker func(e api.Event) bool
	client  *RustClient
}

func (w *timelineWaiter) Waitf(t ct.TestLike, s time.Duration, format string, args ...any) {
	t.Helper()
	err := w.TryWaitf(t, s, format, args...)
	if err != nil {
		ct.Fatalf(t, err.Error())
	}
}

func (w *timelineWaiter) TryWaitf(t ct.TestLike, s time.Duration, format string, args ...any) error {
	t.Helper()

	checkForEvent := func() bool {
		t.Helper()
		// check if it exists in the timeline already
		info := w.client.rooms[w.roomID]
		if info == nil {
			w.client.logToFile(t, "_____checkForEvent[%s] room does not exist", w.client.userID)
			return false
		}
		for _, ev := range info.timeline {
			if ev == nil {
				continue
			}
			if w.checker(*ev) {
				t.Logf("%s: Wait[%s]: event exists in the timeline", w.client.userID, w.roomID)
				return true
			}
		}
		w.client.logToFile(t, "_____checkForEvent[%s] checked %d timeline events and no match", w.client.userID, len(info.timeline))
		return false
	}

	if checkForEvent() {
		return nil // event exists
	}

	updates := make(chan bool, 3)
	var isClosed atomic.Bool
	cancel := w.client.roomsListener.AddListener(func(roomID string) bool {
		if isClosed.Load() {
			return true
		}
		if w.roomID != roomID {
			return false
		}
		if !checkForEvent() {
			return false
		}
		if isClosed.CompareAndSwap(false, true) {
			close(updates)
		}
		return true
	})
	defer cancel()

	// check again in case it was added after the previous checkForEvent but before AddListener
	if checkForEvent() {
		return nil // event exists
	}

	msg := fmt.Sprintf(format, args...)
	// either no timeline or doesn't exist yet, start blocking
	start := time.Now()
	for {
		timeLeft := s - time.Since(start)
		if timeLeft <= 0 {
			return fmt.Errorf("%s (rust): Wait[%s]: timed out: %s", w.client.userID, w.roomID, msg)
		}
		select {
		case <-time.After(timeLeft):
			return fmt.Errorf("%s (rust): Wait[%s]: timed out %s", w.client.userID, w.roomID, msg)
		case <-updates:
			return nil // event exists
		}
	}
}

func mustGetTimeline(t ct.TestLike, room *matrix_sdk_ffi.Room) *matrix_sdk_ffi.Timeline {
	if room == nil {
		ct.Fatalf(t, "mustGetTimeline: room does not exist")
	}
	timeline, err := room.Timeline()
	must.NotError(t, "failed to get room timeline", err)
	return timeline
}

type timelineListener struct {
	fn func(diff []matrix_sdk_ffi.TimelineDiff)
}

func (l *timelineListener) OnUpdate(diff []matrix_sdk_ffi.TimelineDiff) {
	l.fn(diff)
}

func timelineItemToEvent(item *matrix_sdk_ffi.TimelineItem) *api.Event {
	ev := item.AsEvent()
	if ev == nil { // e.g day divider
		return nil
	}
	return eventTimelineItemToEvent(*ev)
}

func eventTimelineItemToEvent(item matrix_sdk_ffi.EventTimelineItem) *api.Event {
	eventID := ""
	switch id := item.EventOrTransactionId.(type) {
	case matrix_sdk_ffi.EventOrTransactionIdEventId:
		eventID = id.EventId
	}
	complementEvent := api.Event{
		ID:     eventID,
		Sender: item.Sender,
	}
	switch k := item.Content.(type) {
	case matrix_sdk_ffi.TimelineItemContentRoomMembership:
		complementEvent.Target = k.UserId
		change := *k.Change
		switch change {
		case matrix_sdk_ffi.MembershipChangeInvited:
			complementEvent.Membership = "invite"
		case matrix_sdk_ffi.MembershipChangeBanned:
			fallthrough
		case matrix_sdk_ffi.MembershipChangeKickedAndBanned:
			complementEvent.Membership = "ban"
		case matrix_sdk_ffi.MembershipChangeJoined:
			fallthrough
		case matrix_sdk_ffi.MembershipChangeInvitationAccepted:
			complementEvent.Membership = "join"
		case matrix_sdk_ffi.MembershipChangeLeft:
			fallthrough
		case matrix_sdk_ffi.MembershipChangeInvitationRevoked:
			fallthrough
		case matrix_sdk_ffi.MembershipChangeInvitationRejected:
			fallthrough
		case matrix_sdk_ffi.MembershipChangeKicked:
			fallthrough
		case matrix_sdk_ffi.MembershipChangeUnbanned:
			complementEvent.Membership = "leave"
		default:
			fmt.Printf("%s unhandled membership %d\n", k.UserId, change)
		}
	case matrix_sdk_ffi.TimelineItemContentMsgLike:
		switch k.Content.Kind.(type) {
		case matrix_sdk_ffi.MsgLikeKindUnableToDecrypt:
			complementEvent.FailedToDecrypt = true
		}
	}

	content := item.Content
	if content != nil {
		switch msglike := content.(type) {
		case matrix_sdk_ffi.TimelineItemContentMsgLike:
			switch msg := msglike.Content.Kind.(type) {
			case matrix_sdk_ffi.MsgLikeKindMessage:
				complementEvent.Text = msg.Content.Body
			}
		}
	}
	return &complementEvent
}

// you call requestDeviceVerification(), then you wait for acceptedVerificationRequest and then you
// call startSasVerification
// you should then receivedVerificationData and approveVerification or declineVerification
type SessionVerificationControllerDelegate struct {
	t          ct.TestLike
	controller *matrix_sdk_ffi.SessionVerificationController
	container  *api.VerificationContainer
	ch         chan api.VerificationStage
	// isVerifiee is set for the incoming (receiver) side so that an incoming
	// request is surfaced as a stage. The outgoing (verifier) side re-receives
	// its own request and must ignore it, matching the JS behaviour.
	isVerifiee bool
}

func (s *SessionVerificationControllerDelegate) DidReceiveVerificationRequest(details matrix_sdk_ffi.SessionVerificationRequestDetails) {
	s.t.Logf("SessionVerificationControllerDelegate.DidReceiveVerificationRequest: sender=%s device=%s flow=%s verifiee=%t",
		details.SenderProfile.UserId, details.DeviceId, details.FlowId, s.isVerifiee)
	if !s.isVerifiee {
		return
	}
	s.container.Modify(func(cc *api.VerificationContainer) {
		cc.VReq.SenderUserID = details.SenderProfile.UserId
		cc.VReq.SenderDeviceID = details.DeviceId
		cc.VReq.TxnID = details.FlowId
	})
	s.ch <- api.NewVerificationStageRequestedReceiver(s.container)
}

func (s *SessionVerificationControllerDelegate) DidAcceptVerificationRequest() {
	s.t.Logf("SessionVerificationControllerDelegate.DidAcceptVerificationRequest")
	s.ch <- api.NewVerificationStageReady(s.container)
}

func (s *SessionVerificationControllerDelegate) DidStartSasVerification() {
	s.t.Logf("SessionVerificationControllerDelegate.DidStartSasVerification")
	s.ch <- api.NewVerificationStageStart(s.container)
}

func (s *SessionVerificationControllerDelegate) DidReceiveVerificationData(data matrix_sdk_ffi.SessionVerificationData) {
	s.t.Logf("SessionVerificationControllerDelegate.DidReceiveVerificationData")
	vData := api.VerificationData{}
	switch d := data.(type) {
	case matrix_sdk_ffi.SessionVerificationDataEmojis:
		var symbols []string
		for _, emoji := range d.Emojis {
			symbols = append(symbols, emoji.Symbol())
		}
		vData.Emojis = symbols
	case matrix_sdk_ffi.SessionVerificationDataDecimals:
		vData.Decimals = d.Values
	}
	s.container.Modify(func(cc *api.VerificationContainer) {
		cc.VData = vData
	})
	s.ch <- api.NewVerificationStageTransitioned(s.container)
}

func (s *SessionVerificationControllerDelegate) DidFail() {
	// Terminal: the SDK only calls this on genuine failure paths (start_sas
	// yielding nothing, or accepting the SAS failing), so emit a terminal stage
	// rather than leaving the test to time out with no signal.
	s.t.Logf("SessionVerificationControllerDelegate.DidFail")
	s.ch <- api.NewVerificationStageCancelled(s.container)
}

func (s *SessionVerificationControllerDelegate) DidCancel() {
	s.t.Logf("SessionVerificationControllerDelegate.DidCancel")
	s.ch <- api.NewVerificationStageCancelled(s.container)
}

func (s *SessionVerificationControllerDelegate) DidFinish() {
	s.t.Logf("SessionVerificationControllerDelegate.DidFinish")
	s.ch <- api.NewVerificationStageDone(s.container)
}

func (s *SessionVerificationControllerDelegate) OnUpdate(status matrix_sdk_ffi.VerificationState) {
	s.container.Modify(func(cc *api.VerificationContainer) {
		var state api.VerificationState
		switch status {
		case matrix_sdk_ffi.VerificationStateUnverified:
			state = api.VerificationStateUnverified
		case matrix_sdk_ffi.VerificationStateVerified:
			state = api.VerificationStateVerified
		case matrix_sdk_ffi.VerificationStateUnknown:
			state = api.VerificationStateUnknown
		}
		cc.VState = state
	})
}
