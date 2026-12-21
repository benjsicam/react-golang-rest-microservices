package gateway

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// NullableAge is an age that a request may leave out (unchanged), set, or set to null (none).
type NullableAge struct {
	Set   bool
	Value *int32
}

// UnmarshalJSON reads a number or null.
func (a *NullableAge) UnmarshalJSON(data []byte) error {
	a.Set = true

	return json.Unmarshal(data, &a.Value)
}

// Schema describes the age as an integer from 0 to 150, or null.
func (NullableAge) Schema(huma.Registry) *huma.Schema {
	minimum, maximum := 0.0, float64(MaxAge)

	schema := &huma.Schema{Type: huma.TypeInteger, Format: "int32", Minimum: &minimum, Maximum: &maximum, Nullable: true, Description: "null for none"}
	schema.PrecomputeMessages()

	return schema
}

// UpdateProfileInput is the fields of the profile to change.
type UpdateProfileInput struct {
	Name *string     `json:"name,omitempty" minLength:"1" maxLength:"100"`
	Age  NullableAge `json:"age,omitzero"`
}

// UpdateEmailInput is a new email, with the current password.
type UpdateEmailInput struct {
	Email           string `json:"email" format:"email" maxLength:"254"`
	CurrentPassword string `json:"currentPassword"`
}

// UpdatePasswordInput is a new password, with the current one.
type UpdatePasswordInput struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword" minLength:"8" maxLength:"72" doc:"8 characters to 72 bytes"`
	ConfirmPassword string `json:"confirmPassword"`
}

// updateUser changes the fields (of the users service's update mask) of an account.
func (g *Gateway) updateUser(ctx context.Context, user *usersv1.User, fields ...string) (*usersv1.User, error) {
	response, err := g.clients.Users.UpdateUser(ctx, &usersv1.UpdateUserRequest{User: user, UpdateMask: &fieldmaskpb.FieldMask{Paths: fields}})

	return response.GetUser(), err
}

func (g *Gateway) registerMe() {
	tags := []string{"me"}

	register(g, huma.Operation{
		OperationID: "getProfile", Method: http.MethodGet, Path: "/me", Tags: tags, Security: signedIn,
		Summary: "Get the signed-in user",
	}, []int{401}, g.getProfile)

	register(g, huma.Operation{
		OperationID: "updateProfile", Method: http.MethodPatch, Path: "/me", Tags: tags, Security: signedIn,
		Summary: "Update the profile", Description: "Changes the name or age, and mails the account the fields that changed.",
	}, []int{400, 401}, g.updateProfile)

	register(g, huma.Operation{
		OperationID: "deleteAccount", Method: http.MethodDelete, Path: "/me", Tags: tags, Security: signedIn, DefaultStatus: http.StatusNoContent,
		Summary: "Delete the account",
	}, []int{401}, g.deleteAccount)

	register(g, huma.Operation{
		OperationID: "updateEmail", Method: http.MethodPut, Path: "/me/email", Tags: tags, Security: signedIn,
		Summary:     "Change the email",
		Description: "Checks the current password, then ends every session and access token of the account on every device, and gives this one new cookies. Mails the new address and the previous one.",
	}, []int{400, 401, 429}, g.updateEmail)

	register(g, huma.Operation{
		OperationID: "updatePassword", Method: http.MethodPut, Path: "/me/password", Tags: tags, Security: signedIn,
		Summary:     "Change the password",
		Description: "Checks the current password, then ends every session and access token of the account on every device, and gives this one new cookies.",
	}, []int{400, 401, 429}, g.updatePassword)
}

func (g *Gateway) getProfile(ctx context.Context, _ *struct{}) (*userOutput, error) {
	user := requestUser(ctx)

	return &userOutput{Body: toUser(user)}, nil
}

func (g *Gateway) updateProfile(ctx context.Context, input *struct{ Body UpdateProfileInput }) (*userOutput, error) {
	user := requestUser(ctx)

	data := &usersv1.User{Id: user.GetId()}

	var fields, changes []string

	if name := input.Body.Name; name != nil {
		data.Name = *name
		fields = append(fields, "name")

		if *name != user.GetName() {
			changes = append(changes, "name")
		}
	}

	if age := input.Body.Age; age.Set {
		data.Age = age.Value
		fields = append(fields, "age")

		if (age.Value == nil) != (user.Age == nil) || (age.Value != nil && *age.Value != user.GetAge()) {
			changes = append(changes, "age")
		}
	}

	if len(fields) == 0 {
		return &userOutput{Body: toUser(user)}, nil
	}

	updated, err := g.updateUser(ctx, data, fields...)
	if err != nil {
		return nil, err
	}

	if len(changes) > 0 {
		list := make([]any, len(changes))
		for i, change := range changes {
			list[i] = change
		}

		g.mailer.Send(ctx, "profile-updated", updated.GetEmail(), map[string]any{"name": updated.GetName(), "changes": list})
	}

	return &userOutput{Body: toUser(updated)}, nil
}

// deleteAccount deletes the account with everything it wrote: the comments on its posts, its own comments and its
// posts, before the account itself. Each step can be run again, so that a failure part way leaves the account in
// place for the client to retry. Every session then ends, on every device.
func (g *Gateway) deleteAccount(ctx context.Context, _ *struct{}) (*struct{}, error) {
	user := requestUser(ctx)

	comments := []Where{{"postAuthorId": user.GetId()}, {"authorId": user.GetId()}}
	for _, where := range comments {
		if _, err := g.clients.Comments.DeleteComments(ctx, &commentsv1.DeleteCommentsRequest{Where: whereJSON(where)}); err != nil {
			return nil, err
		}
	}

	if _, err := g.clients.Posts.DeletePosts(ctx, &postsv1.DeletePostsRequest{Where: whereJSON(Where{"authorId": user.GetId()})}); err != nil {
		return nil, err
	}

	if _, err := g.clients.Users.DeleteUsers(ctx, &usersv1.DeleteUsersRequest{Where: whereJSON(Where{"id": user.GetId()})}); err != nil {
		return nil, err
	}

	// The account is gone by then: its sessions are revoked, and the cookies cleared, whatever happens, even when the
	// client has gone
	clearAuthCookies(exchangeOf(ctx).writer, g.config.Environment.IsProduction())

	if err := g.auth.RevokeSessions(context.WithoutCancel(ctx), user.GetId()); err != nil {
		g.logger.ErrorContext(ctx, "Failed to revoke the sessions of a deleted account", logging.Err(err))
	}

	return &struct{}{}, nil
}

// isCurrentPassword is whether this is the account's password. The signed-in user comes from the users service's
// cache, which never holds the password hash: it is read from the database, only here.
func (g *Gateway) isCurrentPassword(ctx context.Context, user *usersv1.User, password string) (bool, error) {
	response, err := g.clients.Users.FindUser(ctx, &usersv1.FindUserRequest{Where: whereJSON(Where{"id": user.GetId()})})
	if err != nil {
		return false, err
	}

	return g.passwords.Compare(password, response.GetUser().GetPasswordHash()), nil
}

// revokeOtherSessions ends, after a change of credentials (email or password), every session on every device, every
// access token and any password reset link; the request that made the change continues with new tokens.
func (g *Gateway) revokeOtherSessions(ctx context.Context, userID string) error {
	tokens, err := g.auth.RevokeAllSessions(ctx, userID)
	if err != nil {
		return err
	}

	// A reset link mailed before (possibly to the previous address) no longer works either
	if err := g.resets.Revoke(ctx, userID); err != nil {
		return err
	}

	g.setSession(ctx, tokens)

	return nil
}

func (g *Gateway) updateEmail(ctx context.Context, input *struct{ Body UpdateEmailInput }) (*userOutput, error) {
	user := requestUser(ctx)

	if err := g.limiter.Consume(ctx, Hit{PasswordCheckPerAccount, user.GetId()}); err != nil {
		return nil, err
	}

	// The password first, so that only the account's owner learns whether an email is taken
	matches, err := g.isCurrentPassword(ctx, user, input.Body.CurrentPassword)
	if err != nil {
		return nil, err
	}

	if !matches {
		return nil, userInputError(MsgUpdateEmailFailed)
	}

	taken, err := g.emailTaken(ctx, input.Body.Email)
	if err != nil {
		return nil, err
	}

	if taken {
		return nil, userInputError(MsgEmailTaken)
	}

	previousEmail := user.GetEmail()

	// Every session ends before the email changes, as after it: if Redis fails, the email stays as it was, rather than
	// changing while stolen sessions carry on
	if err := g.auth.RevokeSessions(ctx, user.GetId()); err != nil {
		return nil, err
	}

	updated, err := g.updateUser(ctx, &usersv1.User{Id: user.GetId(), Email: input.Body.Email}, "email")
	if isAlreadyExists(err) {
		return nil, userInputError(MsgEmailTaken)
	}

	if err != nil {
		return nil, err
	}

	// Sessions first: a login that checked the old credentials while they were changing gets no lasting session
	if err := g.revokeOtherSessions(ctx, user.GetId()); err != nil {
		return nil, err
	}

	if err := g.limiter.Reset(ctx, Hit{PasswordCheckPerAccount, user.GetId()}); err != nil {
		g.logger.ErrorContext(ctx, "Failed to clear the password checks of an account", logging.Err(err))
	}

	// Both addresses: the previous one so that its owner learns of a change they did not make
	g.mailer.Send(ctx, "email-changed", updated.GetEmail(), map[string]any{"name": updated.GetName()})
	g.mailer.Send(ctx, "email-changed-previous", previousEmail, map[string]any{"name": updated.GetName()})

	return &userOutput{Body: toUser(updated)}, nil
}

func (g *Gateway) updatePassword(ctx context.Context, input *struct{ Body UpdatePasswordInput }) (*userOutput, error) {
	user := requestUser(ctx)

	if err := g.limiter.Consume(ctx, Hit{PasswordCheckPerAccount, user.GetId()}); err != nil {
		return nil, err
	}

	matches, err := g.isCurrentPassword(ctx, user, input.Body.CurrentPassword)
	if err != nil {
		return nil, err
	}

	if !matches || input.Body.NewPassword != input.Body.ConfirmPassword {
		return nil, userInputError(MsgUpdatePasswordFailed)
	}

	hash, err := g.passwords.Hash(input.Body.NewPassword)
	if err != nil {
		return nil, err
	}

	// Every session ends before the password changes, as after it: if Redis fails, the password stays as it was,
	// rather than changing while stolen sessions carry on
	if err := g.auth.RevokeSessions(ctx, user.GetId()); err != nil {
		return nil, err
	}

	updated, err := g.updateUser(ctx, &usersv1.User{Id: user.GetId(), PasswordHash: hash}, "password_hash")
	if err != nil {
		return nil, err
	}

	// Sessions first: a login that checked the old credentials while they were changing gets no lasting session
	if err := g.revokeOtherSessions(ctx, user.GetId()); err != nil {
		return nil, err
	}

	if err := g.limiter.Reset(ctx, Hit{PasswordCheckPerAccount, user.GetId()}); err != nil {
		g.logger.ErrorContext(ctx, "Failed to clear the password checks of an account", logging.Err(err))
	}

	g.mailer.Send(ctx, "password-changed", updated.GetEmail(), map[string]any{"name": updated.GetName()})

	return &userOutput{Body: toUser(updated)}, nil
}
