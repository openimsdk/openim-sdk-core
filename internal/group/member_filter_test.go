package group

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/openimsdk/openim-sdk-core/v3/pkg/ccontext"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/common"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/db"
	"github.com/openimsdk/openim-sdk-core/v3/pkg/db/model_struct"
	"github.com/openimsdk/openim-sdk-core/v3/sdk_struct"
	"github.com/openimsdk/protocol/group"
	"github.com/openimsdk/protocol/sdkws"
)

func TestMembersByJoinTime_FiltersAllMembers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req group.GetGroupMembersInfoReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := &group.GetGroupMembersInfoResp{}
		for _, id := range req.UserIDs {
			resp.Members = append(resp.Members, &sdkws.GroupMemberFullInfo{GroupID: "g1", UserID: id, JoinTime: 40})
		}
		data, _ := json.Marshal(map[string]any{"errCode": 0, "data": resp})
		_, _ = w.Write(data)
	}))
	defer server.Close()
	dir := t.TempDir()
	ctx := ccontext.WithInfo(ccontext.WithOperationID(context.Background(), t.Name()),
		&ccontext.GlobalConfig{UserID: "me", Token: "test", IMConfig: &sdk_struct.IMConfig{ApiAddr: server.URL}})
	database, err := db.NewDataBase(ctx, "me", dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close(ctx)
	g := NewGroup(make(chan common.Cmd2Value, 1))
	g.SetDataBase(database)
	g.SetLoginUserID("me")

	// u4 is known only by ID, its details are still on the server.
	err = database.SetVersionSync(ctx, &model_struct.LocalVersionSync{Table: g.groupAndMemberVersionTableName(), EntityID: "g1", UIDList: []string{"u1", "u2", "u3", "u4"}})
	if err != nil {
		t.Fatal(err)
	}
	err = database.BatchInsertGroupMember(ctx, []*model_struct.LocalGroupMember{
		{GroupID: "g1", UserID: "u1", JoinTime: 10}, {GroupID: "g1", UserID: "u2", JoinTime: 20}, {GroupID: "g1", UserID: "u3", JoinTime: 30}})
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name          string
		offset, count int32
		begin, end    int64
		exclude, want []string
	}{
		{"period", 0, 10, 15, 35, nil, []string{"u3", "u2"}},
		{"excluded users", 0, 10, 15, 50, []string{"u3"}, []string{"u4", "u2"}},
		{"second page", 2, 2, 0, 50, nil, []string{"u2", "u1"}},
	} {
		members, err := g.GetGroupMemberListByJoinTimeFilter(ctx, "g1", tt.offset, tt.count, tt.begin, tt.end, tt.exclude)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		var got []string
		for _, m := range members {
			got = append(got, m.UserID)
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}
