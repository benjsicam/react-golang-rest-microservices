package gateway

import (
	"errors"
	"net/url"
	"time"

	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/app"
)

// Config is the gateway's configuration, from the environment.
type Config struct {
	Environment app.Environment `env:"APP_ENV" envDefault:"production"`
	LogLevel    string          `env:"LOG_LEVEL"`
	LogFormat   string          `env:"LOG_FORMAT"`

	HTTPPort string `env:"HTTP_PORT" envDefault:"3000"`
	// CORSOrigins are the origins, other than the gateway's own, that browsers may call the API from with the user's
	// cookies: comma-separated (https://app.example.com). None by default.
	CORSOrigins string `env:"CORS_ORIGINS"`
	// TrustProxy says which proxies to believe about the client's address: see ParseTrustProxy.
	TrustProxy string `env:"TRUST_PROXY"`

	RedisHost     string `env:"REDIS_HOST" envDefault:"localhost"`
	RedisPort     string `env:"REDIS_PORT" envDefault:"6379"`
	RedisPassword string `env:"REDIS_PASSWORD"`

	AccessTokenSecret  string `env:"JWT_ACCESSTOKEN_SECRET,required,notEmpty"`
	RefreshTokenSecret string `env:"JWT_REFRESHTOKEN_SECRET,required,notEmpty"`
	JWTIssuer          string `env:"JWT_ISSUER"`
	JWTAudience        string `env:"JWT_AUDIENCE"`

	// PasswordResetURL is the web app's page that password reset links lead to.
	PasswordResetURL string `env:"PASSWORD_RESET_URL,required"`

	// GRPCTimeoutMS is how long a call to a microservice may take, in milliseconds (10 s by default).
	GRPCTimeoutMS int `env:"GRPC_TIMEOUT_MS"`

	UsersServiceURL    string `env:"USERS_SVC_URL,required,notEmpty"`
	PostsServiceURL    string `env:"POSTS_SVC_URL,required,notEmpty"`
	CommentsServiceURL string `env:"COMMENTS_SVC_URL,required,notEmpty"`
	MailerServiceURL   string `env:"MAILER_SVC_URL,required,notEmpty"`
	SearchServiceURL   string `env:"SEARCH_SVC_URL,required,notEmpty"`
}

// GRPCTimeout is how long a call to a microservice may take; zero for the default.
func (c Config) GRPCTimeout() time.Duration {
	if c.GRPCTimeoutMS <= 0 {
		return 0
	}

	return time.Duration(c.GRPCTimeoutMS) * time.Millisecond
}

// ParsePasswordResetURL is the page that reset links lead to: an http(s) URL, or the gateway does not start.
func ParsePasswordResetURL(value string) (*url.URL, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return nil, errors.New("PASSWORD_RESET_URL must be the URL of the page where users choose a new password")
	}

	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, errors.New("PASSWORD_RESET_URL must be an http(s) URL")
	}

	return parsed, nil
}
