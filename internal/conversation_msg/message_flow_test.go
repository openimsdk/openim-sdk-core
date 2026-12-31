package conversation_msg

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/openimsdk/openim-sdk-core/v3/internal/group"
	"github.com/openimsdk/openim-sdk-core/v3/internal/interaction"
	"github.com/openimsdk/openim-sdk-core/v3/internal/relation"
	"github.com/openimsdk/openim-sdk-core/v3/internal/third/file"
	"github.com/openimsdk/openim-sdk-core/v3/internal/user"
	"github.com/openimsdk/openim-sdk-core/v3/open_im_sdk_callback"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/ccontext"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/common"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/constant"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/db"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/db/model_struct"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/sdkerrs"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/utils"
	"github.com/openimsdk/openim-sdk-core/v3/sdk_struct"
	"github.com/openimsdk/protocol/sdkws"
)

// These tests run the conversation module on a SQLite file of their own. HTTP and long connection requests
// end at local servers.

const (
	flowSelf   = "alice"
	flowPeer   = "bob"
	flowSingle = "si_alice_bob"
	flowGroup  = "sg_g1"
)

// flowListener implements only the callbacks these tests can trigger.
type flowListener struct {
	open_im_sdk_callback.OnConversationListener
	open_im_sdk_callback.OnAdvancedMsgListener
	mu       sync.Mutex
	received []string
	revoked  []string
}

func (l *flowListener) OnSyncServerProgress(int)               {}
func (l *flowListener) OnNewConversation(string)               {}
func (l *flowListener) OnConversationChanged(string)           {}
func (l *flowListener) OnTotalUnreadMessageCountChanged(int32) {}
func (l *flowListener) OnRecvC2CReadReceipt(string)            {}

func (l *flowListener) OnRecvNewMessage(message string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.received = append(l.received, message)
}

func (l *flowListener) OnNewRecvMessageRevoked(message string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.revoked = append(l.revoked, message)
}

type flowConnListener struct{}

func (flowConnListener) OnConnecting()                 {}
func (flowConnListener) OnConnectSuccess()             {}
func (flowConnListener) OnConnectFailed(int32, string) {}
func (flowConnListener) OnKickedOffline()              {}
func (flowConnListener) OnUserTokenExpired()           {}
func (flowConnListener) OnUserTokenInvalid(string)     {}

type flowEnv struct {
	*Conversation
	t        *testing.T
	ctx      context.Context
	cancel   context.CancelFunc
	listener *flowListener
}

// newFlowEnv answers every HTTP request with an empty result, so no user or group is known to the server.
// Long connection requests are answered with wsErrCode.
func newFlowEnv(t *testing.T, wsErrCode int) *flowEnv {
	t.Helper()
	enc, comp := interaction.NewGobEncoder(), interaction.NewGzipCompressor()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			_, _ = w.Write([]byte(`{"errCode":0,"data":{}}`))
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req interaction.GeneralWsReq
			raw, err := comp.DecompressWithPool(frame)
			if err != nil || enc.Decode(raw, &req) != nil {
				return
			}
			out, err := enc.Encode(interaction.GeneralWsResp{ReqIdentifier: req.ReqIdentifier, MsgIncr: req.MsgIncr,
				OperationID: req.OperationID, ErrCode: wsErrCode, ErrMsg: "test"})
			if err != nil {
				return
			}
			if out, err = comp.CompressWithPool(out); err != nil || conn.WriteMessage(websocket.BinaryMessage, out) != nil {
				return
			}
		}
	}))
	t.Cleanup(func() { server.CloseClientConnections(); server.Close() })

	dir := t.TempDir() + "/"
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ctx = ccontext.WithInfo(ctx, &ccontext.GlobalConfig{UserID: flowSelf, Token: "test", IMConfig: &sdk_struct.IMConfig{
		PlatformID: 1, ApiAddr: server.URL, WsAddr: "ws" + strings.TrimPrefix(server.URL, "http"), DataDir: dir}})
	ctx = ccontext.WithOperationID(ctx, t.Name())
	database, err := db.NewDataBase(ctx, flowSelf, dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close(context.Background()) })

	queue := make(chan common.Cmd2Value, 100)
	conn := interaction.NewLongConnMgr(ctx, func(map[string][]int32) {}, make(chan common.Cmd2Value, 100), make(chan common.Cmd2Value, 1))
	conn.SetListener(func() open_im_sdk_callback.OnConnListener { return flowConnListener{} })
	u := user.NewUser(queue)
	u.SetDataBase(database)
	u.SetLoginUserID(flowSelf)
	rel := relation.NewRelation(queue, u)
	rel.SetDataBase(database)
	rel.SetLoginUserID(flowSelf)
	g := group.NewGroup(queue)
	g.SetDataBase(database)
	g.SetLoginUserID(flowSelf)
	e := &flowEnv{t: t, ctx: ctx, cancel: cancel, listener: &flowListener{},
		Conversation: NewConversation(conn, nil, queue, rel, g, u, file.NewFile())}
	e.SetDataBase(database)
	e.SetLoginUserID(flowSelf)
	e.SetConversationListener(func() open_im_sdk_callback.OnConversationListener { return e.listener })
	e.SetMsgListener(func() open_im_sdk_callback.OnAdvancedMsgListener { return e.listener })
	return e
}

func (e *flowEnv) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *flowEnv) addConversation(conversationID string, sessionType int32, unread int32) {
	e.t.Helper()
	c := &model_struct.LocalConversation{ConversationID: conversationID, ConversationType: sessionType, UnreadCount: unread, LatestMsgSendTime: 1}
	if sessionType == constant.SingleChatType {
		c.UserID = flowPeer
	} else {
		c.GroupID = "g1"
	}
	e.must(e.db.InsertConversation(e.ctx, c))
}

func (e *flowEnv) conversation(conversationID string) *model_struct.LocalConversation {
	e.t.Helper()
	c, err := e.db.GetConversation(e.ctx, conversationID)
	e.must(err)
	return c
}

func (e *flowEnv) latestMsgID(conversationID string) string {
	e.t.Helper()
	latest := e.conversation(conversationID).LatestMsg
	if latest == "" {
		return ""
	}
	var m sdk_struct.MsgStruct
	e.must(json.Unmarshal([]byte(latest), &m))
	return m.ClientMsgID
}

func (e *flowEnv) addMessage(conversationID string, seq int64, status int32) {
	e.t.Helper()
	e.must(e.db.BatchInsertMessageList(e.ctx, conversationID, []*model_struct.LocalChatLog{{ClientMsgID: flowMsgID(seq), Seq: seq, SendTime: 1000 + seq,
		SendID: flowPeer, ContentType: constant.Text, Content: `{"content":"hi"}`, Status: status}}))
}

func flowMsgID(seq int64) string { return "m" + string(rune('0'+seq)) }

func flowText(seq int64) *sdkws.MsgData {
	return &sdkws.MsgData{ClientMsgID: flowMsgID(seq), ServerMsgID: "s" + flowMsgID(seq), Seq: seq, SendTime: 1000 + seq, SendID: flowPeer, RecvID: flowSelf,
		SessionType: constant.SingleChatType, ContentType: constant.Text, Content: []byte(`{"content":"hi"}`), Options: map[string]bool{}}
}

func flowMsgs(conversationID string, msgs ...*sdkws.MsgData) map[string]*sdkws.PullMsgs {
	return map[string]*sdkws.PullMsgs{conversationID: {Msgs: msgs}}
}

func TestInsertLocalMessage_IntoANewConversation(t *testing.T) {
	e := newFlowEnv(t, 0)
	e.must(e.insertMessageToLocalStorage(e.ctx, flowSingle, &model_struct.LocalChatLog{ClientMsgID: flowMsgID(1), SendID: flowSelf}))
	if _, err := e.db.GetMessage(e.ctx, flowSingle, flowMsgID(1)); err != nil {
		t.Fatal(err)
	}
}

func TestReceive_ConversationWithUnknownUserIsCreated(t *testing.T) {
	e := newFlowEnv(t, 0) // the server does not know bob
	e.doMsgNew(common.Cmd2Value{Ctx: e.ctx, Value: sdk_struct.CmdNewMsgComeToConversation{Msgs: flowMsgs(flowSingle, flowText(1))}})
	if _, err := e.db.GetConversation(e.ctx, flowSingle); err != nil {
		t.Fatalf("the message arrived but its conversation is missing: %v", err)
	}
}

func TestReinstall_KeepsAttachedInfo(t *testing.T) {
	e := newFlowEnv(t, 0)
	e.addConversation(flowSingle, constant.SingleChatType, 0)
	msg := flowText(1)
	msg.AttachedInfo = `{"burnDuration":30}`
	msg.Options[constant.IsNotPrivate] = false
	e.doMsgSyncByReinstalled(common.Cmd2Value{Ctx: e.ctx, Value: sdk_struct.CmdMsgSyncInReinstall{Msgs: flowMsgs(flowSingle, msg), Total: 1}})
	stored, err := e.db.GetMessage(e.ctx, flowSingle, flowMsgID(1))
	e.must(err)
	var info sdk_struct.AttachedInfoElem
	e.must(json.Unmarshal([]byte(stored.AttachedInfo), &info))
	if !info.IsPrivateChat || info.BurnDuration != 30 {
		t.Fatalf("attached info %s lost the private chat settings", stored.AttachedInfo)
	}
}

func TestRevoke_DeletedMessageDoesNotBecomeTheLatest(t *testing.T) {
	e := newFlowEnv(t, 0)
	e.addConversation(flowSingle, constant.SingleChatType, 0)
	e.addMessage(flowSingle, 1, constant.MsgStatusSendSuccess)
	e.addMessage(flowSingle, 2, constant.MsgStatusHasDeleted)
	e.must(e.revokeMessage(e.ctx, &sdkws.RevokeMsgTips{ConversationID: flowSingle, Seq: 1, RevokerUserID: flowPeer, SesstionType: constant.SingleChatType}))
	if got := e.latestMsgID(flowSingle); got != flowMsgID(1) {
		t.Fatalf("latest message %q, want the revoked %q", got, flowMsgID(1))
	}
}

func TestRevoke_OfADeletedMessageIsStillReported(t *testing.T) {
	e := newFlowEnv(t, 0)
	e.addConversation(flowSingle, constant.SingleChatType, 0)
	e.addMessage(flowSingle, 1, constant.MsgStatusHasDeleted)
	e.must(e.revokeMessage(e.ctx, &sdkws.RevokeMsgTips{ConversationID: flowSingle, Seq: 1, RevokerUserID: flowPeer, SesstionType: constant.SingleChatType}))
	if len(e.listener.revoked) != 1 || e.latestMsgID(flowSingle) != "" {
		t.Fatalf("reported %d revokes, latest message %q", len(e.listener.revoked), e.latestMsgID(flowSingle))
	}
}

func TestRevoke_InGroupWithoutRevokerInfoHidesTheMessage(t *testing.T) {
	e := newFlowEnv(t, 0) // nothing is known about the members of the group
	e.addConversation(flowGroup, constant.ReadGroupChatType, 0)
	e.addMessage(flowGroup, 1, constant.MsgStatusSendSuccess)
	e.must(e.revokeMessage(e.ctx, &sdkws.RevokeMsgTips{ConversationID: flowGroup, Seq: 1, RevokerUserID: flowPeer, SesstionType: constant.ReadGroupChatType}))
	stored, err := e.db.GetMessageBySeq(e.ctx, flowGroup, 1)
	e.must(err)
	if stored.ContentType != constant.RevokeNotification {
		t.Fatal("the revoked message is still readable")
	}
}

func TestRevoke_OwnRevokeTimeIsInMilliseconds(t *testing.T) {
	e := newFlowEnv(t, 0)
	e.addConversation(flowSingle, constant.SingleChatType, 0)
	e.must(e.db.BatchInsertMessageList(e.ctx, flowSingle, []*model_struct.LocalChatLog{{ClientMsgID: flowMsgID(1), Seq: 1, SendTime: time.Now().UnixMilli(),
		SendID: flowSelf, ContentType: constant.Text, Content: `{"content":"hi"}`, Status: constant.MsgStatusSendSuccess}}))
	before := time.Now().UnixMilli()
	e.must(e.revokeOneMessage(e.ctx, flowSingle, flowMsgID(1)))
	var got sdk_struct.MessageRevoked
	e.must(json.Unmarshal([]byte(e.listener.revoked[0]), &got))
	if got.RevokeTime < before {
		t.Fatalf("revoke time %d is not in milliseconds", got.RevokeTime)
	}
}

func (e *flowEnv) read(sessionType int32, conversationID string, hasReadSeq int64, seqs ...int64) {
	e.t.Helper()
	tips := &sdkws.MarkAsReadTips{MarkAsReadUserID: flowSelf, ConversationID: conversationID, HasReadSeq: hasReadSeq, Seqs: seqs}
	content := utils.StructToJsonString(&sdkws.NotificationElem{Detail: utils.StructToJsonString(tips)})
	e.must(e.doReadDrawing(e.ctx, &sdkws.MsgData{Content: []byte(content), SessionType: sessionType}))
}

func TestReadOnAnotherDevice_PartOfAGroupKeepsTheRestUnread(t *testing.T) {
	e := newFlowEnv(t, 0)
	e.addConversation(flowGroup, constant.ReadGroupChatType, 10)
	e.maxSeqRecorder.Set(flowGroup, 10)
	e.read(constant.ReadGroupChatType, flowGroup, 7)
	if got := e.conversation(flowGroup).UnreadCount; got != 3 {
		t.Fatalf("unread count %d, want 3", got)
	}
	e.read(constant.ReadGroupChatType, flowGroup, 10)
	if got := e.conversation(flowGroup).UnreadCount; got != 0 {
		t.Fatalf("unread count %d, want 0", got)
	}
}

func TestReadOnAnotherDevice_ConversationWithoutLatestMessage(t *testing.T) {
	e := newFlowEnv(t, 0)
	e.addConversation(flowSingle, constant.SingleChatType, 1)
	e.addMessage(flowSingle, 1, constant.MsgStatusSendSuccess)
	e.maxSeqRecorder.Set(flowSingle, 1)
	e.read(constant.SingleChatType, flowSingle, 1, 1) // fails if an empty latest message is an error
	if got := e.conversation(flowSingle).UnreadCount; got != 0 {
		t.Fatalf("unread count %d, want 0", got)
	}
}

type flowSendCallback struct{}

func (flowSendCallback) OnError(int32, string) {}
func (flowSendCallback) OnSuccess(string)      {}
func (flowSendCallback) OnProgress(int)        {}

func (e *flowEnv) connect() {
	fgCtx, cancel := context.WithCancelCause(e.ctx)
	e.t.Cleanup(func() { cancel(nil) })
	e.LongConnMgr.Run(e.ctx, fgCtx)
	for deadline := time.Now().Add(5 * time.Second); !e.LongConnMgr.IsConnected(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatal("not connected")
		}
	}
}

// The server never confirmed the message and it did not come back through the sync either.
func TestSend_TimeoutIsAnError(t *testing.T) {
	e := newFlowEnv(t, sdkerrs.NetworkTimeoutError)
	e.addConversation(flowSingle, constant.SingleChatType, 0)
	e.must(e.db.BatchInsertMessageList(e.ctx, flowSingle, []*model_struct.LocalChatLog{{ClientMsgID: flowMsgID(1), SendID: flowSelf, Status: constant.MsgStatusSending}}))
	e.connect()
	s := &sdk_struct.MsgStruct{ClientMsgID: flowMsgID(1), SendID: flowSelf, RecvID: flowPeer, ContentType: constant.Text, Content: "{}", SessionType: constant.SingleChatType}
	_, err := e.sendMessageToServer(e.ctx, s, e.conversation(flowSingle), flowSendCallback{}, nil, nil, map[string]bool{}, false)
	if !sdkerrs.ErrNetworkTimeOut.Is(err) {
		t.Fatalf("got %v, want a timeout, nil is reported to the app as success", err)
	}
	stored, err := e.db.GetMessage(e.ctx, flowSingle, flowMsgID(1))
	e.must(err)
	if stored.Status != constant.MsgStatusSendFailed {
		t.Fatalf("status %d, want %d", stored.Status, constant.MsgStatusSendFailed)
	}
}

func TestSendNotOss_OnlineOnlyPictureReachesTheServer(t *testing.T) {
	const refused = 4321
	e := newFlowEnv(t, refused)
	e.connect()
	ctx := context.WithValue(e.ctx, ccontext.CtxCallback, open_im_sdk_callback.SendMsgCallBack(flowSendCallback{}))
	s := &sdk_struct.MsgStruct{ClientMsgID: flowMsgID(1), SendID: flowSelf, ContentType: constant.Picture, PictureElem: &sdk_struct.PictureElem{}, Status: constant.MsgStatusSending}
	_, err := e.sendMessageNotOss(ctx, s, flowPeer, "", nil, true)
	if err == nil || !strings.Contains(err.Error(), "4321") {
		t.Fatalf("got %v, want the answer of the server", err)
	}
}
