// The posts microservice: the blog's posts over gRPC.
package main

import (
	"google.golang.org/grpc"

	postsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/posts/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/service"
	"github.com/benjsicam/react-golang-rest-microservices/internal/posts"
	"github.com/benjsicam/react-golang-rest-microservices/internal/posts/migrations"
)

func main() {
	service.Main(func() {
		service.RunDatabaseService(service.DatabaseService{
			Name:       posts.Name,
			Services:   []string{postsv1.PostService_ServiceDesc.ServiceName, searchv1.SearchFeedService_ServiceDesc.ServiceName},
			Migrations: migrations.FS,
			Register: func(server *grpc.Server, database service.Database) {
				postsv1.RegisterPostServiceServer(server, posts.NewServer(database))
				searchv1.RegisterSearchFeedServiceServer(server, posts.NewSearchFeed(database))
			},
		})
	})
}
