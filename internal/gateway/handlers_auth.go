package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/logging"
)

// SignupInput is a new account.
type SignupInput struct {
	Name     string `json:"name" minLength:"1" maxLength:"100"`
	Email    string `json:"email" format:"email" maxLength:"254"`
	Password string `json:"password" minLength:"8" maxLength:"72" doc:"8 characters to 72 bytes"`
	Age      *int32 `json:"age,omitempty" minimum:"0" maximum:"150" nullable:"true" doc:"null for none"`
}

// LoginInput is the credentials of a login.
type LoginInput struct {
	Email    string `json:"email" format:"email"`
	Password string `json:"password"`
}

// ForgotPasswordInput is the email of an account that forgot its password.
type ForgotPasswordInput struct {
	Email string `json:"email" format:"email"`
}

// ResetPasswordInput is a new password, with the token of a reset link.
type ResetPasswordInput struct {
	Token           string `json:"token" doc:"The token of the password reset link"`
	NewPassword     string `json:"newPassword" minLength:"8" maxLength:"72" doc:"8 characters to 72 bytes"`
	ConfirmPassword string `json:"confirmPassword"`
}

type userOutput struct {
	Body User
}

func whereJSON(where Where) string {
	encoded, _ := json.Marshal(where)

	return string(encoded)
}

// findUserByEmail is the account of an email, with its password hash, or nil.
func (g *Gateway) findUserByEmail(ctx context.Context, email string) (*usersv1.User, error) {
	response, err := g.clients.Users.FindUser(ctx, &usersv1.FindUserRequest{Where: whereJSON(Where{"email": email})})
	if isNotFound(err) {
		return nil, nil
	}

	return response.GetUser(), err
}

// emailTaken is whether an account has the email.
func (g *Gateway) emailTaken(ctx context.Context, email string) (bool, error) {
	response, err := g.clients.Users.CountUsers(ctx, &usersv1.CountUsersRequest{Where: whereJSON(Where{"email": email})})

	return response.GetCount() > 0, err
}

func (g *Gateway) registerAuth() {
	tags := []string{"auth"}

	register(g, huma.Operation{
		OperationID: "signup", Method: http.MethodPost, Path: "/auth/signup", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Create an account", Description: "Mails a welcome. Log in afterwards to start a session.",
	}, []int{400, 429}, g.signup)

	register(g, huma.Operation{
		OperationID: "login", Method: http.MethodPost, Path: "/auth/login", Tags: tags,
		Summary: "Log in", Description: "Starts a session: sets the access token and refresh token cookies (HTTP only, SameSite=Strict).",
	}, []int{400, 429}, g.login)

	register(g, huma.Operation{
		OperationID: "refresh", Method: http.MethodPost, Path: "/auth/refresh", Tags: tags, Security: withRefreshToken,
		Summary:     "Refresh the session",
		Description: "Replaces both cookies. A refresh token works once: one used a second time (a copy, possibly stolen) ends its session, and both holders must log in again.",
	}, []int{401, 429}, g.refresh)

	register(g, huma.Operation{
		OperationID: "logout", Method: http.MethodPost, Path: "/auth/logout", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Log out", Description: "Ends the session of the refresh token cookie, so that a copy of it stops working, and clears the cookies.",
	}, nil, g.logout)

	register(g, huma.Operation{
		OperationID: "forgotPassword", Method: http.MethodPost, Path: "/auth/forgot-password", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary:     "Ask for a password reset link",
		Description: "Mails a link to reset the password, valid for 30 minutes, if the email has an account. The answer is the same either way.",
	}, []int{400, 429}, g.forgotPassword)

	register(g, huma.Operation{
		OperationID: "resetPassword", Method: http.MethodPost, Path: "/auth/reset-password", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Reset the password", Description: "Sets a new password with the token of a reset link, which then stops working, and ends every session of the account.",
	}, []int{400, 429}, g.resetPassword)
}

func (g *Gateway) signup(ctx context.Context, input *struct{ Body SignupInput }) (*userOutput, error) {
	if err := g.limiter.Consume(ctx, Hit{SignupPerIP, clientIP(ctx)}); err != nil {
		return nil, err
	}

	taken, err := g.emailTaken(ctx, input.Body.Email)
	if err != nil {
		return nil, err
	}

	if taken {
		return nil, userInputError(MsgEmailTaken)
	}

	hash, err := g.passwords.Hash(input.Body.Password)
	if err != nil {
		return nil, err
	}

	// The users service's unique index on email refuses a signup that raced another for the same email
	response, err := g.clients.Users.CreateUser(ctx, &usersv1.CreateUserRequest{
		Name: input.Body.Name, Email: input.Body.Email, PasswordHash: hash, Age: input.Body.Age,
	})
	if isAlreadyExists(err) {
		return nil, userInputError(MsgEmailTaken)
	}

	if err != nil {
		return nil, err
	}

	user := response.GetUser()
	g.mailer.Send(ctx, "welcome", user.GetEmail(), map[string]any{"name": user.GetName()})

	return &userOutput{Body: toUser(user)}, nil
}

func (g *Gateway) login(ctx context.Context, input *struct{ Body LoginInput }) (*userOutput, error) {
	account := AccountKey(input.Body.Email)
	ip := clientIP(ctx)
	failures := []Hit{{LoginFailuresPerAccountAndIP, account + ":" + ip}, {LoginFailuresPerAccount, account}}

	// Checked before the account is looked up, and the same for every email, known or not. Each attempt reserves a
	// failure against the account at once, so that parallel attempts cannot all pass a limit that none has reached
	// yet; a login that works gives its reservation back (with the counts cleared), so that only failures count
	if err := g.limiter.Consume(ctx, Hit{LoginPerIP, ip}); err != nil {
		return nil, err
	}

	if err := g.limiter.Reserve(ctx, failures...); err != nil {
		return nil, err
	}

	// An unknown email gets the same answer, after the same work, as a wrong password, so that neither the message
	// nor the response time tells whether an account exists
	user, version, matches, err := g.checkLogin(ctx, input.Body)
	if err != nil {
		// Not a failed login, but a failed check: it does not count against the account
		if releaseErr := g.limiter.Release(context.WithoutCancel(ctx), failures...); releaseErr != nil {
			g.logger.ErrorContext(ctx, "Failed to release a login reservation", logging.Err(releaseErr))
		}

		return nil, err
	}

	if !matches {
		// The account key (a hash of the email) ties failures together without keeping the email in the logs
		g.logger.WarnContext(ctx, "Login failed", slog.String("account", account))

		return nil, userInputError(MsgLoginFailed)
	}

	if err := g.limiter.Reset(ctx, failures...); err != nil {
		return nil, err
	}

	tokens, err := g.auth.StartSession(ctx, user.GetId(), version)
	if err != nil {
		return nil, err
	}

	g.setSession(ctx, tokens)

	return &userOutput{Body: toUser(user)}, nil
}

// checkLogin looks up the account of a login and checks its password. The token version is read before the password
// is checked: a reset that changes the password after the lookup revokes this version.
func (g *Gateway) checkLogin(ctx context.Context, input LoginInput) (*usersv1.User, int64, bool, error) {
	user, err := g.findUserByEmail(ctx, input.Email)
	if err != nil {
		return nil, 0, false, err
	}

	if user == nil {
		g.passwords.Compare(input.Password, g.passwords.Dummy())

		return nil, 0, false, nil
	}

	// The token version first, and the password hash after it: a password reset ends every session once the password
	// has changed, so a hash read before the change comes with a version the reset has already revoked.
	version, err := g.auth.TokenVersion(ctx, user.GetId())
	if err != nil {
		return nil, 0, false, err
	}

	current, err := g.clients.Users.FindUser(ctx, &usersv1.FindUserRequest{Where: whereJSON(Where{"id": user.GetId()})})
	if isNotFound(err) {
		g.passwords.Compare(input.Password, g.passwords.Dummy())

		return nil, 0, false, nil
	}

	if err != nil {
		return nil, 0, false, err
	}

	user = current.GetUser()

	return user, version, g.passwords.Compare(input.Password, user.GetPasswordHash()), nil
}

func (g *Gateway) refresh(ctx context.Context, _ *struct{}) (*userOutput, error) {
	session, err := g.currentSession(ctx)
	if err != nil {
		return nil, err
	}

	if err := g.limiter.Consume(ctx, Hit{RefreshPerIP, clientIP(ctx)}); err != nil {
		return nil, err
	}

	tokens, rotated, err := g.auth.RotateSession(ctx, session)
	if err != nil {
		return nil, err
	}

	// A refresh token works once. A second use means two holders, one of them possibly a thief: the session was
	// revoked, and both must log in again.
	if !rotated {
		g.logger.WarnContext(ctx, "Refresh token reused: session revoked", slog.String("userId", session.User.ID))
		clearAuthCookies(exchangeOf(ctx).writer, g.config.Environment.IsProduction())

		return nil, unauthenticated()
	}

	g.setSession(ctx, tokens)

	return &userOutput{Body: *session.User}, nil
}

// logout revokes the session of the refresh token, so that a copy of it cannot be used, and clears the cookies.
func (g *Gateway) logout(ctx context.Context, _ *struct{}) (*struct{}, error) {
	// The cookies go whatever happens: the user asked to be logged out of this browser
	clearAuthCookies(exchangeOf(ctx).writer, g.config.Environment.IsProduction())

	if err := g.auth.EndSession(ctx, exchangeOf(ctx).cookie(RefreshTokenCookie)); err != nil {
		return nil, err
	}

	return &struct{}{}, nil
}

// forgotPassword mails a password reset link to the account of the email, if there is one. The answer is always the
// same, and comes before the account is even looked up, so that neither it nor its timing tells whether the email has
// an account.
func (g *Gateway) forgotPassword(ctx context.Context, input *struct{ Body ForgotPasswordInput }) (*struct{}, error) {
	email := input.Body.Email

	if err := g.limiter.Consume(ctx, Hit{ForgotPasswordPerIP, clientIP(ctx)}, Hit{ForgotPasswordPerAccount, AccountKey(email)}); err != nil {
		return nil, err
	}

	ctx = context.WithoutCancel(ctx)

	g.mailer.wg.Go(func() {
		if err := g.mailPasswordReset(ctx, email); err != nil {
			g.logger.ErrorContext(ctx, "Password reset not sent", logging.Err(err))
		}
	})

	return &struct{}{}, nil
}

func (g *Gateway) mailPasswordReset(ctx context.Context, email string) error {
	user, err := g.findUserByEmail(ctx, email)
	if err != nil || user == nil {
		return err
	}

	link, err := g.resets.Create(ctx, user.GetId())
	if err != nil {
		return err
	}

	g.mailer.send(ctx, "password-reset", user.GetEmail(), map[string]any{
		"name": user.GetName(), "resetUrl": link, "expiresInMinutes": int(PasswordResetTTL.Minutes()),
	})

	return nil
}

// resetPassword sets a new password with the token of a reset link, which then stops working. Every session of the
// account ends, as after a password change, and the caller logs in with the new password.
func (g *Gateway) resetPassword(ctx context.Context, input *struct{ Body ResetPasswordInput }) (*struct{}, error) {
	if err := g.limiter.Consume(ctx, Hit{ResetPasswordPerIP, clientIP(ctx)}); err != nil {
		return nil, err
	}

	// Before the token is used up, so that a typo does not cost the user their link
	if input.Body.NewPassword != input.Body.ConfirmPassword {
		return nil, userInputError(MsgResetPasswordFailed)
	}

	// Also before the token is used up, and before anyone is signed out: a password that is too short changes nothing
	hash, err := g.passwords.Hash(input.Body.NewPassword)
	if err != nil {
		return nil, err
	}

	claim, err := g.resets.Consume(ctx, input.Body.Token)
	if err != nil {
		return nil, err
	}

	if claim == nil {
		return nil, userInputError(MsgInvalidResetLink)
	}

	user, err := g.changePassword(ctx, claim.UserID, hash)
	if err != nil {
		// The password did not change: the link works again, until its deadline, so that the user can retry
		if restoreErr := g.resets.Restore(context.WithoutCancel(ctx), claim); restoreErr != nil {
			g.logger.ErrorContext(ctx, "Failed to restore a password reset link", logging.Err(restoreErr))
		}

		return nil, err
	}

	if discardErr := g.resets.Discard(ctx, claim); discardErr != nil {
		g.logger.ErrorContext(ctx, "Failed to discard a used password reset link", logging.Err(discardErr))
	}

	// The account was deleted since the link was sent
	if user == nil {
		return nil, userInputError(MsgInvalidResetLink)
	}

	// The password has changed and the link is spent, so what follows is logged if it fails, not answered as a failed
	// reset: the user would retry with a link that no longer works, and miss the mail that the password changed.

	// And again once it has: a login that checked the old password while it was changing gets no lasting session
	if err := g.auth.RevokeSessions(ctx, user.GetId()); err != nil {
		g.logger.ErrorContext(ctx, "Failed to end the sessions of an account after a password reset", slog.String("userId", user.GetId()), logging.Err(err))
	}

	// Whoever locked the account out with wrong passwords no longer stops its owner from logging in
	account := AccountKey(user.GetEmail())
	if err := g.limiter.Reset(ctx, Hit{LoginFailuresPerAccount, account}, Hit{LoginFailuresPerAccountAndIP, account + ":" + clientIP(ctx)}); err != nil {
		g.logger.ErrorContext(ctx, "Failed to clear the login failures of an account after a password reset", logging.Err(err))
	}

	g.mailer.Send(ctx, "password-changed", user.GetEmail(), map[string]any{"name": user.GetName()})

	return &struct{}{}, nil
}

// changePassword sets the password of an account after a reset, and returns the account, or nil if it no longer
// exists. Every session and access token ends before the password changes: if Redis fails, the password stays as it
// was, rather than changing while stolen sessions carry on.
func (g *Gateway) changePassword(ctx context.Context, userID, hash string) (*usersv1.User, error) {
	if err := g.auth.RevokeSessions(ctx, userID); err != nil {
		return nil, err
	}

	response, err := g.updateUser(ctx, &usersv1.User{Id: userID, PasswordHash: hash}, "password_hash")
	if isNotFound(err) {
		return nil, nil
	}

	return response, err
}
