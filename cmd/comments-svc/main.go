// The comments microservice: the blog's comments over gRPC.
package main

import (
	"google.golang.org/grpc"

	commentsv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/comments/v1"
	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/comments"
	"github.com/benjsicam/react-golang-rest-microservices/internal/comments/migrations"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/service"
)

func main() {
	service.Main(func() {
		service.RunDatabaseService(service.DatabaseService{
			Name:       comments.Name,
			Services:   []string{commentsv1.CommentService_ServiceDesc.ServiceName, searchv1.SearchFeedService_ServiceDesc.ServiceName},
			Migrations: migrations.FS,
			Register: func(server *grpc.Server, database service.Database) {
				commentsv1.RegisterCommentServiceServer(server, comments.NewServer(database))
				searchv1.RegisterSearchFeedServiceServer(server, comments.NewSearchFeed(database))
			},
		})
	})
}
