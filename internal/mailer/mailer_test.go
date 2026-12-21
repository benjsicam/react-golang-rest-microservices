package mailer_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	mailerv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/mailer/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/mailer"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/testenv"
)

type sent struct {
	to   string
	mail mailer.Rendered
}

type fakeSender struct {
	sent []sent
	err  error
}

func (f *fakeSender) Send(_ context.Context, to string, mail mailer.Rendered) error {
	if f.err != nil {
		return f.err
	}

	f.sent = append(f.sent, sent{to: to, mail: mail})

	return nil
}

func setup(t *testing.T) (mailerv1.MailerServiceClient, *fakeSender) {
	t.Helper()

	renderer, err := mailer.NewRenderer()
	require.NoError(t, err)

	sender := &fakeSender{}
	conn := testenv.Serve(t, func(server *grpc.Server) {
		mailerv1.RegisterMailerServiceServer(server, mailer.NewServer(renderer, sender, slog.New(slog.DiscardHandler)))
	})

	return mailerv1.NewMailerServiceClient(conn), sender
}

func data(t *testing.T, values map[string]any) *structpb.Struct {
	t.Helper()

	s, err := structpb.NewStruct(values)
	require.NoError(t, err)

	return s
}

func TestSendMail(t *testing.T) {
	client, sender := setup(t)
	ctx := context.Background()

	_, err := client.SendMail(ctx, &mailerv1.SendMailRequest{
		Template: "password-reset",
		To:       "jane@example.com",
		Data:     data(t, map[string]any{"name": "<b>Jane</b>", "resetUrl": "https://blog.example/reset?token=a&b", "expiresInMinutes": 30, "basedir": "/etc"}),
	})
	require.NoError(t, err)
	require.Len(t, sender.sent, 1)

	mail := sender.sent[0]
	assert.Equal(t, "jane@example.com", mail.to)
	assert.Equal(t, "Reset your password", mail.mail.Subject)
	assert.Contains(t, mail.mail.HTML, "Hi &lt;b&gt;Jane&lt;/b&gt;,", "what users typed is escaped")
	assert.Contains(t, mail.mail.HTML, `href="https://blog.example/reset?token=a&amp;b"`)
	assert.Contains(t, mail.mail.HTML, "for 30 minutes")
	assert.Contains(t, mail.mail.HTML, "<title>Reset your password</title>")
	assert.Contains(t, mail.mail.Text, "Hi <b>Jane</b>,")
	assert.Contains(t, mail.mail.Text, "https://blog.example/reset?token=a&b")

	_, err = client.SendMail(ctx, &mailerv1.SendMailRequest{Template: "profile-updated", To: "jane@example.com", Data: data(t, map[string]any{"name": "Jane", "changes": []any{"name", "age"}})})
	require.NoError(t, err)
	assert.Contains(t, sender.sent[1].mail.HTML, "Changed: name, age.")
}

func TestSendMailRefusesInvalidRequests(t *testing.T) {
	client, sender := setup(t)
	ctx := context.Background()

	tests := []struct {
		request *mailerv1.SendMailRequest
		message string
	}{
		{&mailerv1.SendMailRequest{Template: "../../etc/passwd", To: "a@b.co"}, mailer.MsgUnknownTemplate},
		{&mailerv1.SendMailRequest{Template: "welcome", To: "a@b.co, c@d.co", Data: data(t, map[string]any{"name": "A"})}, mailer.MsgInvalidRecipient},
		{&mailerv1.SendMailRequest{Template: "welcome", To: "Jane <a@b.co>", Data: data(t, map[string]any{"name": "A"})}, mailer.MsgInvalidRecipient},
		{&mailerv1.SendMailRequest{Template: "welcome", To: "a@b.co\r\nBcc: c@d.co", Data: data(t, map[string]any{"name": "A"})}, mailer.MsgInvalidRecipient},
		{&mailerv1.SendMailRequest{Template: "welcome", To: "a@b.co", Data: data(t, map[string]any{"name": " "})}, "The name field is missing or invalid."},
		{&mailerv1.SendMailRequest{Template: "welcome", To: "a@b.co"}, "The name field is missing or invalid."},
		{&mailerv1.SendMailRequest{Template: "password-reset", To: "a@b.co", Data: data(t, map[string]any{"name": "A", "resetUrl": "javascript:alert(1)", "expiresInMinutes": 30})}, "The resetUrl field is missing or invalid."},
		{&mailerv1.SendMailRequest{Template: "password-reset", To: "a@b.co", Data: data(t, map[string]any{"name": "A", "resetUrl": "https://x.y/r", "expiresInMinutes": 1.5})}, "The expiresInMinutes field is missing or invalid."},
		{&mailerv1.SendMailRequest{Template: "profile-updated", To: "a@b.co", Data: data(t, map[string]any{"name": "A", "changes": []any{}})}, "The changes field is missing or invalid."},
		{&mailerv1.SendMailRequest{Template: "profile-updated", To: "a@b.co", Data: data(t, map[string]any{"name": "A", "changes": []any{1}})}, "The changes field is missing or invalid."},
	}

	for _, test := range tests {
		_, err := client.SendMail(ctx, test.request)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), test.message)
		assert.Equal(t, test.message, status.Convert(err).Message())
	}

	assert.Empty(t, sender.sent)
}

func TestSendMailFailure(t *testing.T) {
	client, sender := setup(t)
	sender.err = errors.New("connection refused")

	_, err := client.SendMail(context.Background(), &mailerv1.SendMailRequest{Template: "welcome", To: "a@b.co", Data: data(t, map[string]any{"name": "A"})})
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Equal(t, "Internal error.", status.Convert(err).Message(), "the cause is logged, not answered")
}

func TestEveryTemplateRenders(t *testing.T) {
	renderer, err := mailer.NewRenderer()
	require.NoError(t, err)

	samples := map[mailer.FieldType]any{mailer.Text: "x", mailer.URL: "https://x.y", mailer.Minutes: float64(5), mailer.List: []any{"a"}}

	for name, definition := range mailer.Templates {
		values := map[string]any{}
		for field, kind := range definition.Fields {
			values[field] = samples[kind]
		}

		context, invalid := mailer.Context(definition, values)
		require.Empty(t, invalid, name)

		rendered, err := renderer.Render(name, context)
		require.NoError(t, err, name)
		assert.Equal(t, definition.Subject, rendered.Subject)
		assert.NotEmpty(t, rendered.Text)
	}
}

func TestNewSMTPSender(t *testing.T) {
	_, err := mailer.NewSMTPSender(mailer.SMTPConfig{Port: 70000})
	require.Error(t, err)

	_, err = mailer.NewSMTPSender(mailer.SMTPConfig{From: "not an address"})
	require.Error(t, err)

	_, err = mailer.NewSMTPSender(mailer.SMTPConfig{Secure: true})
	require.NoError(t, err)

	sender, err := mailer.NewSMTPSender(mailer.SMTPConfig{Host: "127.0.0.1", Port: 1})
	require.NoError(t, err)
	require.Error(t, sender.Send(context.Background(), "a@b.co", mailer.Rendered{Subject: "s", Text: "t", HTML: "h"}))
}

func TestPlainTextQuotesEveryLineOfAComment(t *testing.T) {
	renderer, err := mailer.NewRenderer()
	require.NoError(t, err)

	rendered, err := renderer.Render("new-comment", map[string]any{
		"postAuthor": "Ada\n\nLovelace", "commentAuthor": "Bob", "comment": "First line\r\n\nThird line", "post": "Hello\nWorld",
	})
	require.NoError(t, err)

	// Names and titles stay on their line, and no line of the comment reads as the mail's own words
	assert.Equal(t, "Hi Ada Lovelace,\n\nBob commented on your post \"Hello World\":\n\n> First line\n>\n> Third line\n", rendered.Text)
}
