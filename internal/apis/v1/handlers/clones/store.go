package clones

import (
	"errors"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/mongo"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/clones"
	"go.mongodb.org/mongo-driver/bson"
	driver "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// store keeps the clone tasks, so any control answers a task's state and an
// admin finds what a task created.
type store interface {
	save(task *clones.Task) error
	get(id string) (*clones.Task, error)
}

type mongoStore struct {
	mongo *mongo.Helper
}

func (s *mongoStore) save(task *clones.Task) error {
	return s.mongo.UpdateOne(
		clones.Db,
		clones.TaskCollection,
		bson.M{"id": task.Id},
		bson.M{"$set": task},
		options.Update().SetUpsert(true),
	)
}

func (s *mongoStore) get(id string) (*clones.Task, error) {
	result, err := s.mongo.Get(clones.Db, clones.TaskCollection, bson.M{"id": id})
	if err != nil {
		return nil, err
	}

	task := &clones.Task{}
	err = result.Decode(task)
	if errors.Is(err, driver.ErrNoDocuments) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}

	return task, nil
}
