// The users microservice: accounts and credentials over gRPC.
package main

import (
	"google.golang.org/grpc"

	searchv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/search/v1"
	usersv1 "github.com/benjsicam/react-golang-rest-microservices/gen/blog/users/v1"
	"github.com/benjsicam/react-golang-rest-microservices/internal/platform/service"
	"github.com/benjsicam/react-golang-rest-microservices/internal/users"
	"github.com/benjsicam/react-golang-rest-microservices/internal/users/migrations"
)

func main() {
	service.Main(func() {
		service.RunDatabaseService(service.DatabaseService{
			Name:       users.Name,
			Services:   []string{usersv1.UserService_ServiceDesc.ServiceName, searchv1.SearchFeedService_ServiceDesc.ServiceName},
			Migrations: migrations.FS,
			Register: func(server *grpc.Server, database service.Database) {
				usersv1.RegisterUserServiceServer(server, users.NewServer(database))
				searchv1.RegisterSearchFeedServiceServer(server, users.NewSearchFeed(database))
			},
		})
	})
}
