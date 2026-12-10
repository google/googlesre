// Copyright 2020 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Binary upload-backend saves photos and tags to backend storage.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"net"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"

	"app/blobstore"
	"app/blobstore/gcs"
	"app/blobstore/s3"
	"app/metadatastore"
	"app/metadatastore/firestoredb"
	"app/metadatastore/redisdb"
	pb "app/protos"
	"github.com/golang/glog"
	"github.com/nfnt/resize"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	firestoreLatestPath   = flag.String("firestore_latest_path", "latest", "path for storing latest images")
	firestoreLatestPhotos = flag.Uint("firestore_latest_photos", 10, "number of latest images to store")
	firestoreProject      = flag.String("firestore_project", "sre-classroom-image-server", "firestore project to use for storing tags")
	firestoreDatabase     = flag.String("firestore_database", "(default)", "firestore database to use for storing tags")
	firestoreDryRun       = flag.Bool("firestore_dry_run", false, "disable firestore writes")
	listenPort            = flag.String("listen_port", ":8080", "start server on this port")
	redisAddr             = flag.String("redis_addr", "localhost:6379", "redis address to use for storing tags when firestore_project is empty")
	s3AccessKey           = flag.String("s3_access_key", "", "access key for the s3-compatible endpoint")
	s3Bucket              = flag.String("s3_bucket", "photos", "bucket name to use on the s3-compatible endpoint")
	s3Endpoint            = flag.String("s3_endpoint", "localhost:9000", "s3-compatible endpoint (host:port) to use for storing photos when storage_bucket is empty")
	s3SecretKey           = flag.String("s3_secret_key", "", "secret key for the s3-compatible endpoint")
	s3UseSSL              = flag.Bool("s3_use_ssl", false, "use TLS when connecting to the s3-compatible endpoint")
	storageBucket         = flag.String("storage_bucket", "", "GCS storage bucket to use for storing photos; if empty, S3 stoarge is used instead")
	storageDryRun         = flag.Bool("storage_dry_run", false, "disable storage bucket writes")
	thumbnailHeight       = flag.Uint("thumbnail_height", 180, "height of the generated photo thumbnail")
	thumbnailPrefix       = flag.String("thumbnail_prefix", "thumbnail_", "name prefix to use for storing thumbnails")
	thumbnailWidth        = flag.Uint("thumbnail_width", 320, "width of the generated photo thumbnail")
	latestIdxFirestore    = rand.Uint32()

	// validNameRe constrains user names and hashtags to a safe Firestore
	// collection-id charset, preventing path traversal into other collections.
	validNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

// hashtagPrefix namespaces hashtag-index collections so that /search cannot
// be used to enumerate unrelated top-level collections (per-user indexes,
// "latest", etc.). Must match the prefix used by search-backend.
const hashtagPrefix = "tag:"

// UploadPhotoServer implements the UploadPhoto GRPC service.
type UploadPhotoServer struct {
	newBlobs blobstore.New
	newMeta  metadatastore.New
}

// Upload method stores the photo and generated thumbnail to blob storage.
func (s *UploadPhotoServer) Upload(ctx context.Context, request *pb.UploadPhotoRequest) (*pb.UploadPhotoResponse, error) {
	thumb, err := makeThumbnail(request.Image, *thumbnailWidth, *thumbnailHeight)
	if err != nil {
		glog.Errorf("photo resize failed: %v", err)
		return nil, err
	}

	if *storageDryRun {
		return &pb.UploadPhotoResponse{}, nil
	}

	start := time.Now()
	blobs, err := s.newBlobs(ctx)
	if err != nil {
		glog.Errorf("blob store failed: %v", err)
		return nil, err
	}
	defer blobs.Close()
	delta := time.Since(start)
	if delta > 150*time.Millisecond {
		glog.Error("storage client took: ", delta)
	}

	errors := make(chan error)

	go func() {
		start := time.Now()
		err := blobs.Write(ctx, request.ObjName, request.Image)
		if err != nil {
			err = fmt.Errorf("photo write failed: %v", err)
		}
		delta := time.Since(start)
		if delta > 150*time.Millisecond {
			glog.Error("photo write took: ", delta)
		}
		errors <- err
	}()

	go func() {
		start := time.Now()
		err := blobs.Write(ctx, *thumbnailPrefix+request.ObjName, thumb)
		if err != nil {
			err = fmt.Errorf("thumbnail write failed: %v", err)
		}
		delta := time.Since(start)
		if delta > 150*time.Millisecond {
			glog.Error("thumbnail write took: ", delta)
		}
		errors <- err
	}()

	var failure error
	for i := 0; i < 2; i++ {
		err := <-errors
		if err != nil {
			glog.Error(err)
			if failure == nil {
				failure = err
			}
		}
	}

	if failure != nil {
		return nil, failure
	} else {
		return &pb.UploadPhotoResponse{}, nil
	}
}

func makeThumbnail(photo []byte, width, height uint) ([]byte, error) {
	r := bytes.NewReader(photo)
	img, format, err := image.Decode(r)
	if err != nil {
		return nil, fmt.Errorf("photo decode failed: %v", err)
	}

	thumb := resize.Thumbnail(width, height, img, resize.NearestNeighbor)

	var b bytes.Buffer
	if format == "jpeg" {
		err = jpeg.Encode(&b, thumb, nil)
	} else if format == "png" {
		err = png.Encode(&b, thumb)
	} else if format == "gif" {
		err = gif.Encode(&b, thumb, nil)
	} else {
		err = fmt.Errorf("unsuported image format: %s", format)
	}
	if err != nil {
		return nil, fmt.Errorf("thumbnail encode failed: %v", err)
	}

	return b.Bytes(), nil
}

// CreateMetadata method stores image user and tags into the metadata store.
func (s *UploadPhotoServer) CreateMetadata(ctx context.Context, request *pb.CreateMetadataRequest) (*pb.CreateMetadataResponse, error) {
	if !validNameRe.MatchString(request.User) || request.User == *firestoreLatestPath {
		return nil, status.Errorf(codes.InvalidArgument, "invalid user %q", request.User)
	}
	for _, tag := range request.Hashtags {
		if !validNameRe.MatchString(tag) || tag == *firestoreLatestPath {
			return nil, status.Errorf(codes.InvalidArgument, "invalid hashtag %q", tag)
		}
	}

	if *firestoreDryRun {
		return &pb.CreateMetadataResponse{}, nil
	}

	start := time.Now()
	client, err := firestore.NewClientWithDatabase(ctx, *firestoreProject, *firestoreDatabase)
	if err != nil {
		glog.Errorf("metadata store failed: %v", err)
		return nil, err
	}
	defer meta.Close()
	delta := time.Since(start)
	if delta > 150*time.Millisecond {
		glog.Error("firestore client took: ", delta)
	}

	timestamp := time.Now().Unix()
	errors := make(chan error)

	// Store photo name under user.
	go func() {
		start := time.Now()
		err := meta.Put(ctx, request.User, request.ObjName, map[string]interface{}{
			"uploaded_time": timestamp,
		})
		if err != nil {
			err = fmt.Errorf("metadata create failed for %s/%s: %v", request.User, request.ObjName, err)
		}
		delta := time.Since(start)
		if delta > 150*time.Millisecond {
			glog.Error("user write took: ", delta)
		}
		errors <- err
	}()

	// Store photo name under tags.
	go func() {
		var err error
		start := time.Now()
		for _, tag := range request.Hashtags {
			err = meta.Put(ctx, hashtagPrefix+tag, request.ObjName, map[string]interface{}{
				"uploaded_time": timestamp,
				"user":          request.User,
			})
			if err != nil {
				err = fmt.Errorf("metadata create failed for %s/%s: %v", tag, request.ObjName, err)
				break
			}
		}
		delta := time.Since(start)
		if delta > 150*time.Millisecond {
			glog.Error("tag write took: ", delta)
		}
		errors <- err
	}()

	// Store photo name under latest.
	go func() {
		index := atomic.AddUint32(&latestIdxFirestore, 1) % uint32(*firestoreLatestPhotos)
		id := strconv.Itoa(int(index))
		start := time.Now()
		err := meta.Put(ctx, *firestoreLatestPath, id, map[string]interface{}{
			"obj_name": request.ObjName,
		})
		if err != nil {
			err = fmt.Errorf("metadata create failed for %s/%s: %v", *firestoreLatestPath, id, err)
		}
		delta := time.Since(start)
		if delta > 150*time.Millisecond {
			glog.Error("latest write took: ", delta)
		}
		errors <- err
	}()

	var failure error
	for i := 0; i < 3; i++ {
		err := <-errors
		if err != nil {
			glog.Error(err)
			if failure == nil {
				failure = err
			}
		}
	}

	if failure != nil {
		return nil, failure
	} else {
		return &pb.CreateMetadataResponse{}, nil
	}
}

func main() {
	flag.Parse()

	listener, err := net.Listen("tcp", *listenPort)
	if err != nil {
		glog.Fatalf("failed to listen on %s: %v", *listenPort, err)
	}

	var newBlobs blobstore.New
	if *storageBucket != "" {
		newBlobs = gcs.New(*storageBucket)
	} else {
		newBlobs = s3.New(*s3Endpoint, *s3Bucket, *s3AccessKey, *s3SecretKey, *s3UseSSL)
	}

	var newMeta metadatastore.New
	if *firestoreProject != "" {
		newMeta = firestoredb.New(*firestoreProject)
	} else {
		newMeta = redisdb.New(*redisAddr)
	}

	server := &UploadPhotoServer{
		newBlobs: newBlobs,
		newMeta:  newMeta,
	}

	grpcServer := grpc.NewServer()
	pb.RegisterUploadPhotoServer(grpcServer, server)

	glog.Infof("starting GRPC server on %s", *listenPort)
	if err := grpcServer.Serve(listener); err != nil {
		glog.Fatalf("failed to serve: %v", err)
	}
}
