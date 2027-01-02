//go:build integration

package users_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	commonv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/common/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/testenv"
	"github.com/benjsicam/react-golang-rest-microservices/internal/users"
	"github.com/benjsicam/react-golang-rest-microservices/internal/users/migrations"
)

func setup(t *testing.T) (usersv1.UserServiceClient, func(id string) bool) {
	t.Helper()

	database := testenv.Database(t, migrations.FS)
	conn := testenv.Serve(t, func(server *grpc.Server) { usersv1.RegisterUserServiceServer(server, users.NewServer(database)) })

	cached := func(id string) bool {
		value, err := database.Redis.Get(context.Background(), "users-svc:user:v1:"+id).Result()

		return err == nil && value != ""
	}

	return usersv1.NewUserServiceClient(conn), cached
}

func create(t *testing.T, client usersv1.UserServiceClient, name, email string, age *int32) *usersv1.User {
	t.Helper()

	response, err := client.CreateUser(context.Background(), &usersv1.CreateUserRequest{Name: name, Email: email, PasswordHash: "$2a$10$hash", Age: age})
	require.NoError(t, err)

	return response.GetUser()
}

func TestUsers(t *testing.T) {
	client, cached := setup(t)
	ctx := context.Background()

	jane := create(t, client, "Jane", "jane@example.com", proto.Int32(30))
	john := create(t, client, "John", "john@example.com", nil)

	assert.Len(t, jane.GetId(), 36)
	assert.Equal(t, "jane@example.com", jane.GetEmail())
	assert.Empty(t, jane.GetPasswordHash(), "never returned but by FindUser")
	assert.Nil(t, john.Age)
	assert.EqualValues(t, 0, jane.GetVersion())

	t.Run("one account per email", func(t *testing.T) {
		_, err := client.CreateUser(ctx, &usersv1.CreateUserRequest{Name: "Jane 2", Email: "jane@example.com"})
		assert.Equal(t, codes.AlreadyExists, status.Code(err))
	})

	t.Run("get reads through the cache", func(t *testing.T) {
		got, err := client.GetUser(ctx, &usersv1.GetUserRequest{Id: jane.GetId()})
		require.NoError(t, err)
		assert.True(t, proto.Equal(jane, got.GetUser()))
		assert.True(t, cached(jane.GetId()))

		_, err = client.GetUser(ctx, &usersv1.GetUserRequest{Id: "0193b3a4-7c1e-7cc0-8000-000000000001"})
		assert.Equal(t, codes.NotFound, status.Code(err))

		_, err = client.GetUser(ctx, &usersv1.GetUserRequest{Id: "nope"})
		assert.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("batch get", func(t *testing.T) {
		got, err := client.BatchGetUsers(ctx, &usersv1.BatchGetUsersRequest{Ids: []string{john.GetId(), jane.GetId(), john.GetId(), "0193b3a4-7c1e-7cc0-8000-000000000001"}})
		require.NoError(t, err)
		require.Len(t, got.GetUsers(), 2)
		assert.True(t, got.GetUsers()[0].GetId() < got.GetUsers()[1].GetId(), "in id order")
		assert.True(t, cached(john.GetId()))
	})

	t.Run("find returns the password hash", func(t *testing.T) {
		got, err := client.FindUser(ctx, &usersv1.FindUserRequest{Where: `{"email":"jane@example.com"}`})
		require.NoError(t, err)
		assert.Equal(t, "$2a$10$hash", got.GetUser().GetPasswordHash())

		_, err = client.FindUser(ctx, &usersv1.FindUserRequest{Where: `{"email":"nobody@example.com"}`})
		assert.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("count", func(t *testing.T) {
		got, err := client.CountUsers(ctx, &usersv1.CountUsersRequest{Where: `{"name":{"contains":"j","mode":"insensitive"}}`})
		require.NoError(t, err)
		assert.EqualValues(t, 2, got.GetCount())

		got, err = client.CountUsers(ctx, &usersv1.CountUsersRequest{Where: `{"age":{"gte":30}}`})
		require.NoError(t, err)
		assert.EqualValues(t, 1, got.GetCount())

		_, err = client.CountUsers(ctx, &usersv1.CountUsersRequest{Where: `{"password":{"equals":"x"}}`})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("update uncaches", func(t *testing.T) {
		require.True(t, cached(jane.GetId()))

		got, err := client.UpdateUser(ctx, &usersv1.UpdateUserRequest{
			User:       &usersv1.User{Id: jane.GetId(), Name: "Janet"},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name", "age"}},
		})
		require.NoError(t, err)
		assert.Equal(t, "Janet", got.GetUser().GetName())
		assert.Nil(t, got.GetUser().Age, "an age in the mask but unset clears it")
		assert.EqualValues(t, 1, got.GetUser().GetVersion())
		assert.False(t, cached(jane.GetId()))

		fresh, err := client.GetUser(ctx, &usersv1.GetUserRequest{Id: jane.GetId()})
		require.NoError(t, err)
		assert.Equal(t, "Janet", fresh.GetUser().GetName())
		assert.False(t, cached(jane.GetId()), "not cached while the write guard holds")

		_, err = client.UpdateUser(ctx, &usersv1.UpdateUserRequest{User: &usersv1.User{Id: jane.GetId(), Email: "john@example.com"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"email"}}})
		assert.Equal(t, codes.AlreadyExists, status.Code(err))

		_, err = client.UpdateUser(ctx, &usersv1.UpdateUserRequest{User: &usersv1.User{Id: jane.GetId()}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"version"}}})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = client.UpdateUser(ctx, &usersv1.UpdateUserRequest{User: &usersv1.User{Id: "0193b3a4-7c1e-7cc0-8000-000000000001"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name"}}})
		assert.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("delete needs a filter and uncaches", func(t *testing.T) {
		_, err := client.DeleteUsers(ctx, &usersv1.DeleteUsersRequest{})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = client.GetUser(ctx, &usersv1.GetUserRequest{Id: john.GetId()})
		require.NoError(t, err)

		got, err := client.DeleteUsers(ctx, &usersv1.DeleteUsersRequest{Where: `{"id":"` + john.GetId() + `"}`})
		require.NoError(t, err)
		assert.EqualValues(t, 1, got.GetCount())
		assert.False(t, cached(john.GetId()))

		_, err = client.GetUser(ctx, &usersv1.GetUserRequest{Id: john.GetId()})
		assert.Equal(t, codes.NotFound, status.Code(err))
	})
}

func TestListPages(t *testing.T) {
	client, _ := setup(t)
	ctx := context.Background()

	names := []string{"Ann", "Bob", "Cid", "Dee", "Eve"}
	for i, name := range names {
		age := new(int32(20 + i%2))
		if i == 2 {
			age = nil
		}

		create(t, client, name, name+"@example.com", age)
	}

	list := func(q *commonv1.Query) *usersv1.ListUsersResponse {
		t.Helper()

		response, err := client.ListUsers(ctx, &usersv1.ListUsersRequest{Query: q})
		require.NoError(t, err)

		return response
	}

	namesOf := func(response *usersv1.ListUsersResponse) []string {
		var result []string
		for _, edge := range response.GetEdges() {
			result = append(result, edge.GetNode().GetName())
		}

		return result
	}

	first := list(&commonv1.Query{OrderBy: `[{"name":"desc"}]`, PageSize: 2})
	assert.Equal(t, []string{"Eve", "Dee"}, namesOf(first))
	assert.True(t, first.GetPageInfo().GetHasNextPage())
	assert.False(t, first.GetPageInfo().GetHasPreviousPage())
	assert.Empty(t, first.GetEdges()[0].GetNode().GetPasswordHash())

	second := list(&commonv1.Query{OrderBy: `[{"name":"desc"}]`, PageSize: 2, After: first.GetPageInfo().GetEndCursor()})
	assert.Equal(t, []string{"Cid", "Bob"}, namesOf(second))
	assert.True(t, second.GetPageInfo().GetHasNextPage())
	assert.True(t, second.GetPageInfo().GetHasPreviousPage())

	last := list(&commonv1.Query{OrderBy: `[{"name":"desc"}]`, PageSize: 2, After: second.GetPageInfo().GetEndCursor()})
	assert.Equal(t, []string{"Ann"}, namesOf(last))
	assert.False(t, last.GetPageInfo().GetHasNextPage())

	back := list(&commonv1.Query{OrderBy: `[{"name":"desc"}]`, PageSize: 2, Before: last.GetPageInfo().GetStartCursor()})
	assert.Equal(t, []string{"Cid", "Bob"}, namesOf(back))
	assert.True(t, back.GetPageInfo().GetHasPreviousPage())
	assert.True(t, back.GetPageInfo().GetHasNextPage())

	// A nullable sort key: NULLs last ascending, and cursors step over them
	var ages []string
	cursor := ""

	for {
		page := list(&commonv1.Query{OrderBy: `[{"age":"asc"}]`, PageSize: 2, After: cursor})
		ages = append(ages, namesOf(page)...)

		if !page.GetPageInfo().GetHasNextPage() {
			break
		}

		cursor = page.GetPageInfo().GetEndCursor()
	}

	assert.Equal(t, []string{"Ann", "Eve", "Bob", "Dee", "Cid"}, ages, "ties by id: creation order")

	filtered := list(&commonv1.Query{Where: `{"OR":[{"name":"Ann"},{"age":{"equals":null}}]}`})
	assert.ElementsMatch(t, []string{"Ann", "Cid"}, namesOf(filtered))

	_, err := client.ListUsers(ctx, &usersv1.ListUsersRequest{Query: &commonv1.Query{After: "garbage"}})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Equal(t, "Invalid cursor.", status.Convert(err).Message())

	gone := list(&commonv1.Query{After: "eyJpZCI6IjAxOTNiM2E0LTdjMWUtN2NjMC04MDAwLTAwMDAwMDAwMDAwMSJ9"})
	assert.Empty(t, gone.GetEdges(), "a cursor whose record is gone gives an empty page")
}
