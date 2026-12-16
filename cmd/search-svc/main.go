// The search microservice: an OpenSearch index of the blog's posts, comments and users, which it keeps up to date
// with their services' search feeds, and searches over gRPC.
package main

import (
	"context"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"

	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/app"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/grpcclient"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/grpcserver"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/service"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/telemetry"
	"github.com/benjsicam/react-golang-rest-microservices/internal/search"
)

type config struct {
	service.Config

	OpenSearch search.OpenSearchConfig

	// The services whose records are indexed, by their search feeds
	UsersServiceURL    string `env:"USERS_SVC_URL,required,notEmpty"`
	PostsServiceURL    string `env:"POSTS_SVC_URL,required,notEmpty"`
	CommentsServiceURL string `env:"COMMENTS_SVC_URL,required,notEmpty"`

	// PollIntervalMS is how often an idle feed is read, in milliseconds: how long a change may take to be found.
	PollIntervalMS int `env:"SEARCH_POLL_INTERVAL_MS" envDefault:"1000"`
}

func main() {
	service.Main(func() {
		config := service.Load[config]()
		logger := config.Logger(search.Name)

		app.Run(logger, func(ctx context.Context) error {
			shutdown, err := telemetry.Setup(ctx, telemetry.Options{
				Service: search.Name, Version: service.Version, Environment: string(config.Environment), Logger: logger,
			})
			if err != nil {
				return err
			}

			defer func() { _ = shutdown(context.WithoutCancel(ctx)) }()

			openSearch, err := search.NewOpenSearch(config.OpenSearch)
			if err != nil {
				return err
			}

			index := search.NewIndex(openSearch, config.OpenSearch.Index, logger)

			feeds := make([]search.Feed, 0, 3)

			for recordType, target := range map[searchv1.RecordType]string{
				searchv1.RecordType_RECORD_TYPE_USER:    config.UsersServiceURL,
				searchv1.RecordType_RECORD_TYPE_POST:    config.PostsServiceURL,
				searchv1.RecordType_RECORD_TYPE_COMMENT: config.CommentsServiceURL,
			} {
				conn, err := grpcclient.Dial(target, 0)
				if err != nil {
					return err
				}

				defer func() { _ = conn.Close() }()

				feeds = append(feeds, search.Feed{Type: recordType, Client: searchv1.NewSearchFeedServiceClient(conn)})
			}

			indexer := search.NewIndexer(index, feeds, logger, time.Duration(config.PollIntervalMS)*time.Millisecond)

			server := grpcserver.New(grpcserver.Options{
				Logger: logger,
				// Not ready while OpenSearch is down: searches would fail
				Health:     func(ctx context.Context) error { return index.Ping(telemetry.Untraced(ctx)) },
				Services:   []string{searchv1.SearchService_ServiceDesc.ServiceName},
				Reflection: !config.Environment.IsProduction(),
			}, func(server *grpc.Server) {
				searchv1.RegisterSearchServiceServer(server, search.NewServer(index))
			})

			group, ctx := errgroup.WithContext(ctx)
			group.Go(func() error { return indexer.Run(ctx) })
			group.Go(func() error { return grpcserver.Serve(ctx, server, config.GRPC.Address(), logger) })

			return group.Wait()
		})
	})
}
