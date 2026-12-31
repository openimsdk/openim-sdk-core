package interaction

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/openimsdk/openim-sdk-core/v3/pkg/ccontext"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/common"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/constant"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/db/db_interface"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/db/model_struct"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/sdkerrs"
	"github.com/openimsdk/openim-sdk-core/v3/sdk_struct"
	"github.com/openimsdk/protocol/sdkws"
)

// These tests pin down how MsgSyncer turns pushes and max seqs into local messages:
// no gap may go unnoticed, nothing is delivered twice, and a failed pull is tried again.
// The server and the local database are in-memory fakes.

const (
	testUser  = "alice"
	testConv  = "si_alice_bob"
	testNotif = "n_alice_bob"
)

type fakeSyncDB struct {
	db_interface.DataBase
	conversationIDs []string
	localSeqs       map[string]int64
	notifSeqs       []*model_struct.NotificationSeqs
	version         *model_struct.LocalAppSDKVersion
	savedNotifSeqs  map[string]int64
}

func (f *fakeSyncDB) GetAllConversationIDList(context.Context) ([]string, error) {
	return f.conversationIDs, nil
}

func (f *fakeSyncDB) CheckConversationNormalMsgSeq(_ context.Context, conversationID string) (int64, error) {
	return f.localSeqs[conversationID], nil
}

func (f *fakeSyncDB) GetNotificationAllSeqs(context.Context) ([]*model_struct.NotificationSeqs, error) {
	return f.notifSeqs, nil
}

func (f *fakeSyncDB) GetAppSDKVersion(context.Context) (*model_struct.LocalAppSDKVersion, error) {
	return f.version, nil
}

func (f *fakeSyncDB) SetAppSDKVersion(_ context.Context, version *model_struct.LocalAppSDKVersion) error {
	f.version = version
	return nil
}

func (f *fakeSyncDB) BatchInsertNotificationSeq(_ context.Context, seqs []*model_struct.NotificationSeqs) error {
	f.savedNotifSeqs = make(map[string]int64)
	for _, s := range seqs {
		f.savedNotifSeqs[s.ConversationID] = s.Seq
	}
	return nil
}

type syncFixture struct {
	t       *testing.T
	ctx     context.Context
	m       *MsgSyncer
	db      *fakeSyncDB
	queue   chan common.Cmd2Value
	maxSeqs map[string]int64 // max seqs on the server
	pullErr bool
	pulls   []*sdkws.SeqRange
}

// newSyncFixture starts a fake server behind the send channel of LongConnMgr.
// Like the real one it returns the newest Num messages of a conversation range and every notification of a range.
func newSyncFixture(t *testing.T, synced map[string]int64) *syncFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f := &syncFixture{
		t:       t,
		ctx:     ccontext.WithInfo(ccontext.WithOperationID(ctx, "test"), &ccontext.GlobalConfig{UserID: testUser, IMConfig: &sdk_struct.IMConfig{}}),
		db:      &fakeSyncDB{},
		queue:   make(chan common.Cmd2Value, 100),
		maxSeqs: make(map[string]int64),
	}
	conn := &LongConnMgr{send: make(chan Message)}
	f.m = NewMsgSyncer(f.queue, nil, conn)
	f.m.SetLoginUserID(testUser)
	f.m.SetDataBase(f.db)
	for id, seq := range synced {
		f.m.syncedMaxSeqs[id] = seq
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case req := <-conn.send:
				req.Resp <- f.serve(req.Message)
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return f
}

func (f *syncFixture) serve(req GeneralWsReq) *GeneralWsResp {
	var resp proto.Message
	switch req.ReqIdentifier {
	case constant.GetNewestSeq:
		resp = &sdkws.GetMaxSeqResp{MaxSeqs: f.maxSeqs}
	case constant.PullMsgByRange:
		var in sdkws.PullMessageBySeqsReq
		if err := proto.Unmarshal(req.Data, &in); err != nil {
			return &GeneralWsResp{ErrCode: 1, ErrMsg: err.Error()}
		}
		f.pulls = append(f.pulls, in.SeqRanges...)
		if f.pullErr {
			return &GeneralWsResp{ErrCode: 500, ErrMsg: "server busy"}
		}
		out := &sdkws.PullMessageBySeqsResp{Msgs: map[string]*sdkws.PullMsgs{}, NotificationMsgs: map[string]*sdkws.PullMsgs{}}
		for _, r := range in.SeqRanges {
			begin := max(r.Begin, 1)
			if IsNotification(r.ConversationID) {
				out.NotificationMsgs[r.ConversationID] = seqMsgs(seqRange(begin, r.End)...)
			} else {
				out.Msgs[r.ConversationID] = seqMsgs(seqRange(max(begin, r.End-r.Num+1), r.End)...)
			}
		}
		resp = out
	default:
		return &GeneralWsResp{ErrCode: 1, ErrMsg: fmt.Sprintf("unexpected request %d", req.ReqIdentifier)}
	}
	data, err := proto.Marshal(resp)
	if err != nil {
		return &GeneralWsResp{ErrCode: 1, ErrMsg: err.Error()}
	}
	return &GeneralWsResp{Data: data}
}

func seqRange(begin, end int64) (seqs []int64) {
	for s := begin; s <= end; s++ {
		seqs = append(seqs, s)
	}
	return seqs
}

func seqMsgs(seqs ...int64) *sdkws.PullMsgs {
	res := &sdkws.PullMsgs{}
	for _, s := range seqs {
		res.Msgs = append(res.Msgs, &sdkws.MsgData{Seq: s, ClientMsgID: fmt.Sprintf("c%d", s)})
	}
	return res
}

func (f *syncFixture) push(conversationID string, seqs ...int64) {
	msgs := map[string]*sdkws.PullMsgs{conversationID: seqMsgs(seqs...)}
	if IsNotification(conversationID) {
		f.m.doPushMsg(f.ctx, &sdkws.PushMessages{NotificationMsgs: msgs})
	} else {
		f.m.doPushMsg(f.ctx, &sdkws.PushMessages{Msgs: msgs})
	}
}

// delivered drains the queue and returns the seqs handed over for each command and conversation, in order.
func (f *syncFixture) delivered(cmd string) map[string][]int64 {
	f.t.Helper()
	res := make(map[string][]int64)
	for {
		select {
		case c := <-f.queue:
			if c.Cmd != cmd {
				f.t.Fatalf("unexpected command %q, want %q", c.Cmd, cmd)
			}
			var msgs map[string]*sdkws.PullMsgs
			switch v := c.Value.(type) {
			case sdk_struct.CmdNewMsgComeToConversation:
				msgs = v.Msgs
			case sdk_struct.CmdMsgSyncInReinstall:
				msgs = v.Msgs
			}
			for id, pull := range msgs {
				for _, m := range pull.Msgs {
					res[id] = append(res[id], m.Seq)
				}
			}
		default:
			return res
		}
	}
}

func (f *syncFixture) pulledRanges() map[string][2]int64 {
	res := make(map[string][2]int64)
	for _, r := range f.pulls {
		res[r.ConversationID] = [2]int64{r.Begin, r.End}
	}
	return res
}

func assertEqual(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func TestPush_ContinuousMessagesAreDeliveredDirectly(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.push(testConv, 11)
	f.push(testConv, 12, 13)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {11, 12, 13}})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(13))
	assertEqual(t, "pulls", len(f.pulls), 0)
}

func TestPush_GapIsPulledFromServer(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.push(testConv, 13)
	assertEqual(t, "pulls", f.pulledRanges(), map[string][2]int64{testConv: {11, 13}})
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {11, 12, 13}})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(13))
}

func TestPush_GapInsideOnePushIsPulled(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.push(testConv, 11, 13)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {11, 12, 13}})
}

func TestPush_FirstMessageOfUnknownConversation(t *testing.T) {
	f := newSyncFixture(t, nil)
	f.push(testConv, 1)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {1}})
	assertEqual(t, "pulls", len(f.pulls), 0)
}

func TestPush_AlreadySyncedMessagesAreIgnored(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.push(testConv, 10)
	f.push(testConv, 8, 9)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(10))
	assertEqual(t, "pulls", len(f.pulls), 0)
}

func TestPush_MessageWithoutSeqDoesNotMoveSyncedSeq(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.push(testConv, 0)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {0}})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(10))
}

func TestPush_FailedPullIsRetriedByTheNextPush(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.pullErr = true
	f.push(testConv, 13)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(10))

	f.pullErr = false
	f.push(testConv, 14)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {11, 12, 13, 14}})
}

func TestPush_NotificationsUseTheirOwnCommand(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testNotif: 3})
	f.push(testNotif, 4)
	f.push(testNotif, 6)
	assertEqual(t, "delivered", f.delivered(constant.CmdNotification), map[string][]int64{testNotif: {4, 5, 6}})
}

// Only the newest messages of a large gap are pulled, older ones are loaded when the user scrolls back.
// Notifications carry state changes, so none of them may be skipped.
func TestSync_LargeGap(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.m.compareSeqsAndBatchSync(f.ctx, map[string]int64{testConv: 60}, defaultPullNums)
	assertEqual(t, "messages", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: seqRange(51, 60)})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(60))

	f = newSyncFixture(t, map[string]int64{testNotif: 10})
	f.m.compareSeqsAndBatchSync(f.ctx, map[string]int64{testNotif: 60}, defaultPullNums)
	assertEqual(t, "notifications", f.delivered(constant.CmdNotification), map[string][]int64{testNotif: seqRange(11, 60)})
}

func TestSync_OnlyPullsConversationsBehindTheServer(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{"si_same": 5, "si_behind": 5, "si_ahead": 9})
	f.m.compareSeqsAndBatchSync(f.ctx, map[string]int64{"si_same": 5, "si_behind": 7, "si_ahead": 5, "si_new": 2, "si_empty": 0}, defaultPullNums)
	assertEqual(t, "pulls", f.pulledRanges(), map[string][2]int64{"si_behind": {6, 7}, "si_new": {0, 2}})
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{"si_behind": {6, 7}, "si_new": {1, 2}})
}

func TestSync_ManyConversationsAreSplitWithoutLoss(t *testing.T) {
	f := newSyncFixture(t, nil)
	server, want := make(map[string]int64), make(map[string][]int64)
	for i := 0; i < 250; i++ {
		id := fmt.Sprintf("si_%d", i)
		server[id], want[id] = 3, []int64{1, 2, 3}
	}
	f.m.compareSeqsAndBatchSync(f.ctx, server, defaultPullNums)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), want)
	assertEqual(t, "synced seqs", f.m.syncedMaxSeqs, server)
}

func TestReconnect_ReportsProgressAndCatchesUp(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.maxSeqs[testConv] = 11
	f.m.doConnected(f.ctx)

	var flags []int
	for len(f.queue) > 0 {
		c := <-f.queue
		v := c.Value.(sdk_struct.CmdNewMsgComeToConversation)
		if c.Cmd == constant.CmdSyncFlag {
			flags = append(flags, v.SyncFlag)
			continue
		}
		assertEqual(t, "command", c.Cmd, constant.CmdNewMsgCome)
		assertEqual(t, "messages", len(v.Msgs[testConv].Msgs), 1)
		flags = append(flags, -1)
	}
	assertEqual(t, "events", flags, []int{constant.MsgSyncBegin, -1, constant.MsgSyncEnd})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(11))
}

func TestLoadSeq_RestoresLocalProgress(t *testing.T) {
	f := newSyncFixture(t, nil)
	f.db.localSeqs = make(map[string]int64)
	want := map[string]int64{testNotif: 8}
	for i := 1; i <= 45; i++ { // more than two partitions of 20
		id := fmt.Sprintf("si_%d", i)
		f.db.conversationIDs = append(f.db.conversationIDs, id)
		f.db.localSeqs[id], want[id] = int64(i), int64(i)
	}
	f.db.notifSeqs = []*model_struct.NotificationSeqs{{ConversationID: testNotif, Seq: 8}}
	if err := f.m.LoadSeq(f.ctx); err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "synced seqs", f.m.syncedMaxSeqs, want)
	assertEqual(t, "reinstalled", f.m.reinstalled, false)
}

func TestReinstall_SkipsOldNotifications(t *testing.T) {
	f := newSyncFixture(t, nil)
	if err := f.m.LoadSeq(f.ctx); err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "reinstalled", f.m.reinstalled, true)

	f.m.compareSeqsAndBatchSync(f.ctx, map[string]int64{testConv: 20, testNotif: 30}, connectPullNums)
	assertEqual(t, "delivered", f.delivered(constant.CmdMsgSyncInReinstall), map[string][]int64{testConv: {20}})
	assertEqual(t, "saved notification seqs", f.db.savedNotifSeqs, map[string]int64{testNotif: 30})
	assertEqual(t, "synced seqs", f.m.syncedMaxSeqs, map[string]int64{testConv: 20, testNotif: 30})
	assertEqual(t, "reinstalled", f.m.reinstalled, false)
	if f.db.version == nil || !f.db.version.Installed {
		t.Fatal("the installation was not recorded, the next start would skip notifications again")
	}
}

func TestPush_DuplicateDoesNotHideAGap(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.push(testConv, 12, 12)
	assertEqual(t, "pulls", f.pulledRanges(), map[string][2]int64{testConv: {11, 12}})
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {11, 12}})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(12))
}

func TestPush_OutOfOrderMessagesAreSorted(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.push(testConv, 13, 11, 12)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {11, 12, 13}})
	assertEqual(t, "pulls", len(f.pulls), 0)
}

func TestPush_SyncedMessagesInFrontOfNewOnesAreSkipped(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.push(testConv, 9, 10, 11)
	assertEqual(t, "delivered", f.delivered(constant.CmdNewMsgCome), map[string][]int64{testConv: {11}})
	assertEqual(t, "pulls", len(f.pulls), 0)
}

// The connection can break again right after it was made. What was sent in between is only found by syncing again.
func TestReconnect_ShortlyAfterAnotherSyncsAgain(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.maxSeqs[testConv] = 10
	f.m.handlePushMsgAndEvent(common.Cmd2Value{Cmd: constant.CmdConnSuccesss, Ctx: f.ctx})
	f.maxSeqs[testConv] = 11
	f.m.handlePushMsgAndEvent(common.Cmd2Value{Cmd: constant.CmdConnSuccesss, Ctx: f.ctx})
	assertEqual(t, "synced seq", f.m.syncedMaxSeqs[testConv], int64(11))
}

func TestMsgSyncer_PanicDoesNotStopTheListener(t *testing.T) {
	f := newSyncFixture(t, map[string]int64{testConv: 10})
	f.m.PushMsgAndMaxSeqCh = make(chan common.Cmd2Value, 2)
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.m.DoListener(ctx) }()
	f.m.PushMsgAndMaxSeqCh <- common.Cmd2Value{Cmd: constant.CmdPushMsg, Ctx: f.ctx, Value: "not a push"}
	f.m.PushMsgAndMaxSeqCh <- common.Cmd2Value{Cmd: constant.CmdPushMsg, Ctx: f.ctx, Value: &sdkws.PushMessages{Msgs: map[string]*sdkws.PullMsgs{testConv: seqMsgs(11)}}}
	select {
	case c := <-f.queue:
		assertEqual(t, "command", c.Cmd, constant.CmdNewMsgCome)
	case <-time.After(2 * time.Second):
		t.Error("the message after the panic was not delivered")
	}
	cancel()
	<-done
}

func newIdleConn() (context.Context, context.CancelFunc, *LongConnMgr) {
	ctx, cancel := context.WithCancel(ccontext.WithOperationID(context.Background(), "test"))
	ctx = ccontext.WithInfo(ctx, &ccontext.GlobalConfig{UserID: testUser, IMConfig: &sdk_struct.IMConfig{}})
	return ctx, cancel, NewLongConnMgr(ctx, nil, nil, nil)
}

func TestSendReqWaitResp_FullQueueRespectsTheDeadline(t *testing.T) {
	ctx, cancel, conn := newIdleConn()
	defer cancel()
	for range cap(conn.send) {
		conn.send <- Message{}
	}
	reqCtx, cancelReq := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelReq()
	res := make(chan error, 1)
	go func() {
		res <- conn.SendReqWaitResp(reqCtx, &sdkws.GetMaxSeqReq{}, constant.GetNewestSeq, &sdkws.GetMaxSeqResp{})
	}()
	select {
	case err := <-res:
		if !sdkerrs.ErrCtxDeadline.Is(err) {
			t.Fatalf("got %v, want %v", err, sdkerrs.ErrCtxDeadline)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the request ignores its deadline")
	}
}

func TestSendReqWaitResp_AfterLogoutReturnsAnError(t *testing.T) {
	ctx, cancel, conn := newIdleConn()
	cancel()
	conn.writePump(ctx)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a request after the logout panics: %v", r)
		}
	}()
	err := conn.SendReqWaitResp(context.WithoutCancel(ctx), &sdkws.GetMaxSeqReq{}, constant.GetNewestSeq, &sdkws.GetMaxSeqResp{})
	if !sdkerrs.ErrLoginOut.Is(err) {
		t.Fatalf("got %v, want %v", err, sdkerrs.ErrLoginOut)
	}
}

func TestSendReqWaitResp_ReportsServerError(t *testing.T) {
	f := newSyncFixture(t, nil)
	f.pullErr = true
	_, err := f.m.pullMsgBySeqRange(f.ctx, map[string][2]int64{testConv: {1, 2}}, 10)
	if err == nil {
		t.Fatal("a server error must not look like an empty result")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected error %v", err)
	}
}
