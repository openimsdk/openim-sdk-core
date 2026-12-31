package conversation_msg

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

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
	"github.com/openimsdk/openim-sdk-core/v3/sdk_struct"
	"github.com/openimsdk/protocol/sdkws"
)

// privateListener implements only the callbacks a received message can trigger.
type privateListener struct {
	open_im_sdk_callback.OnConversationListener
	open_im_sdk_callback.OnAdvancedMsgListener
	received []string
}

func (l *privateListener) OnNewConversation(string)               {}
func (l *privateListener) OnConversationChanged(string)           {}
func (l *privateListener) OnTotalUnreadMessageCountChanged(int32) {}
func (l *privateListener) OnRecvNewMessage(message string)        { l.received = append(l.received, message) }

// A sender can leave the attached info of a private message empty. This must not stop the receiver.
func TestReceive_PrivateMessageWithoutAttachedInfo(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"errCode":0,"data":{}}`))
	}))
	defer server.Close()

	dir := t.TempDir() + "/"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = ccontext.WithInfo(ctx, &ccontext.GlobalConfig{UserID: "alice", Token: "test",
		IMConfig: &sdk_struct.IMConfig{PlatformID: 1, ApiAddr: server.URL, DataDir: dir}})
	ctx = ccontext.WithOperationID(ctx, t.Name())
	database, err := db.NewDataBase(ctx, "alice", dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close(context.Background()) }()
	if err := database.InsertConversation(ctx, &model_struct.LocalConversation{ConversationID: "si_alice_bob",
		ConversationType: constant.SingleChatType, UserID: "bob", LatestMsgSendTime: 1}); err != nil {
		t.Fatal(err)
	}

	queue := make(chan common.Cmd2Value, 100)
	conn := interaction.NewLongConnMgr(ctx, func(map[string][]int32) {}, make(chan common.Cmd2Value, 100), make(chan common.Cmd2Value, 1))
	u := user.NewUser(queue)
	u.SetDataBase(database)
	u.SetLoginUserID("alice")
	rel := relation.NewRelation(queue, u)
	rel.SetDataBase(database)
	rel.SetLoginUserID("alice")
	g := group.NewGroup(queue)
	g.SetDataBase(database)
	g.SetLoginUserID("alice")
	listener := &privateListener{}
	c := NewConversation(conn, nil, queue, rel, g, u, file.NewFile())
	c.SetDataBase(database)
	c.SetLoginUserID("alice")
	c.SetConversationListener(func() open_im_sdk_callback.OnConversationListener { return listener })
	c.SetMsgListener(func() open_im_sdk_callback.OnAdvancedMsgListener { return listener })

	msg := &sdkws.MsgData{SendID: "bob", RecvID: "alice", ClientMsgID: "m1", ServerMsgID: "s1", Seq: 1, SendTime: 1000, CreateTime: 1000,
		SessionType: constant.SingleChatType, ContentType: constant.Text, MsgFrom: constant.UserMsgType,
		Content: []byte(`{"content":"hi"}`), Status: constant.MsgStatusSendSuccess,
		Options: map[string]bool{constant.IsNotPrivate: false}}
	c.doMsgNew(common.Cmd2Value{Ctx: ctx, Value: sdk_struct.CmdNewMsgComeToConversation{
		Msgs: map[string]*sdkws.PullMsgs{"si_alice_bob": {Msgs: []*sdkws.MsgData{msg}}}}})

	if len(listener.received) != 1 {
		t.Fatalf("received %d messages, want 1", len(listener.received))
	}
	var got sdk_struct.MsgStruct
	if err := json.Unmarshal([]byte(listener.received[0]), &got); err != nil {
		t.Fatal(err)
	}
	if got.AttachedInfoElem == nil || !got.AttachedInfoElem.IsPrivateChat {
		t.Fatal("the message is not marked as private")
	}
}
