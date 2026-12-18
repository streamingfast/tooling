package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/storage"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/streamingfast/cli"
	. "github.com/streamingfast/cli"
	"github.com/streamingfast/cli/sflags"
	"github.com/streamingfast/logging"
	"go.uber.org/zap"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

const Unlimited = math.MaxInt64

var client *storage.Client

var zlog, _ = logging.ApplicationLogger("gcs_fast_delete", "github.com/streamingfast/tooling/cmd/gcs_fast_delete",
	logging.WithConsoleToStderr(),
	logging.WithDefaultSpec(".*=info"),
)

func main() {
	Run(
		"gcs_fast_delete <flags> <bucket_or_filename>",
		"Fast delete Google Cloud Storage objects",
		Description(`
			Fast delete Google Cloud Storage objects. Can process either a bucket/prefix
			or a list of individual files.

			The argument can be either:
			- A direct GCS bucket/prefix URL (starts with gs://) - deletes all files matching the prefix
			- A filename containing individual GCS file URLs (one per line, each starting with gs://)

			On buckets with object versioning enabled, a plain delete only turns the live
			version into a noncurrent one. Use --all-versions to permanently delete every
			generation (live and noncurrent) of each matching object. This does not affect
			soft-delete rules: buckets with soft-delete still allow undelete after
			--all-versions is used.
		`),
		ExactArgs(1),
		Flags(func(flags *pflag.FlagSet) {
			flags.BoolP("dry-run", "n", false, "Dry-run the call make it only output filename instead of real delete")
			flags.BoolP("force", "f", false, "Force running the command without asking for user intervention")
			flags.StringP("project", "p", "", "Project to use for the GCS bucket")
			flags.Bool("all-versions", false, "Delete all versions (live and noncurrent generations) of each object, for buckets with versioning enabled")
		}),
		Example(`
			# Delete all files under 'test-bucket' that matches prefix 'folder/element'
			gcs_fast_delete gs://test-bucket/folder/element

			# Delete a specific file (or all files matching this exact prefix)
			gcs_fast_delete gs://test-bucket/folder/element/file.txt

			# Delete specific files listed in a file (each line should be a complete gs:// file URL)
			gcs_fast_delete files_to_delete.txt

			# Dry run to see what would be deleted
			gcs_fast_delete --dry-run gs://test-bucket/folder/element

			# Permanently delete every version of all files under prefix on a versioned bucket
			gcs_fast_delete --all-versions gs://test-bucket/folder/element
		`),
		Execute(executeGCSFastDelete),
	)
}

func executeGCSFastDelete(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	argInput := args[0]

	var err error
	client, err = storage.NewClient(ctx)
	if err != nil {
		return fmt.Errorf("unable to create Google Cloud Storage client: %w", err)
	}
	defer client.Close()

	if looksLikeFilename(argInput) {
		zlog.Info("Input looks like a filename, reading file URLs from file", zap.String("filename", argInput))
		err = processFileList(ctx, cmd, argInput)
		if err != nil {
			return fmt.Errorf("failed to process file list: %w", err)
		}
	} else {
		err = processBucket(ctx, cmd, argInput)
		if err != nil {
			return fmt.Errorf("failed to process bucket %q: %w", argInput, err)
		}
	}

	return nil
}

// object identifies a GCS object, a generation of 0 means the live version.
type object struct {
	name       string
	generation int64
}

func (o object) String() string {
	if o.generation == 0 {
		return o.name
	}

	return fmt.Sprintf("%s#%d", o.name, o.generation)
}

type FileSequence struct {
	Tag  string
	List func(ctx context.Context, count int) iter.Seq2[object, error]
}

func processStream(ctx context.Context, cmd *cobra.Command, bucketName string, fileSequence FileSequence) error {
	zlog.Info("About to run fast delete operation",
		zap.String("bucket", bucketName),
		zap.String("stream", fileSequence.Tag),
	)

	firstFiveFiles := []string{}
	for obj, err := range fileSequence.List(ctx, 5) {
		if err != nil {
			return fmt.Errorf("error reading file from stream: %w", err)
		}

		firstFiveFiles = append(firstFiveFiles, obj.String())
		if len(firstFiveFiles) >= 5 {
			break
		}
	}

	if len(firstFiveFiles) == 0 {
		fmt.Printf("No files from %q file sequence %s, nothing to do\n", bucketName, fileSequence.Tag)
		return nil
	}

	force := sflags.MustGetBool(cmd, "force")
	dryRun := sflags.MustGetBool(cmd, "dry-run")
	allVersions := sflags.MustGetBool(cmd, "all-versions")

	if !force {
		what := "all objects"
		if allVersions {
			what = "all versions (live and noncurrent) of all objects"
		}

		fileList := "- " + strings.Join(firstFiveFiles, "\n- ")
		message := fmt.Sprintf("About to delete %s from GCS bucket %q matching %q, sample files:\n%s\n\nDo you want to continue (dry run: %t)?", what, bucketName, fileSequence.Tag, fileList, dryRun)

		if confirmed, _ := cli.PromptConfirm(message); !confirmed {
			return fmt.Errorf("user aborted deletion for bucket %q", bucketName)
		}
	}

	bucket := createBucketHandle(cmd, bucketName)

	start := time.Now()
	fmt.Println()
	fmt.Printf("Starting deletion for %s (%s)....\n", bucket.BucketName(), fileSequence.Tag)

	ctx, cancelTimeout := context.WithTimeout(ctx, 6*time.Hour)
	defer cancelTimeout()

	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)

	stats := &deleteStats{}
	jobs := make(chan job, 1000)
	var wg sync.WaitGroup

	for range 250 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker(ctx, cmd, abort, stats, jobs)
		}()
	}

	fileCount := 0
	var listErr error
produce:
	for obj, err := range fileSequence.List(ctx, Unlimited) {
		if err != nil {
			listErr = fmt.Errorf("error reading file from stream: %w", err)
			break
		}

		select {
		case jobs <- job{file: obj, bucket: bucket}:
		case <-ctx.Done():
			break produce
		}

		fileCount++
		if fileCount%1000 == 0 {
			zlog.Info("progress", zap.Int("processed", fileCount), zap.String("bucket", bucketName))
		}
	}
	close(jobs)

	fmt.Println("Waiting for jobs to complete ....")
	wg.Wait()

	deleted, failed := stats.deleted.Load(), stats.failed.Load()
	verb := "Deleted"
	if dryRun {
		verb = "Would have deleted"
	}

	fmt.Printf("%s %d files from %s (%s) in %s (%d failed)\n", verb, deleted, bucket.BucketName(), fileSequence.Tag, time.Since(start), failed)

	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return fmt.Errorf("deletion aborted: %w", cause)
	}

	if listErr != nil {
		return listErr
	}

	if failed > 0 {
		return fmt.Errorf("failed to delete %d of %d files", failed, deleted+failed)
	}

	return nil
}

type deleteStats struct {
	deleted atomic.Int64
	failed  atomic.Int64
}

func processBucket(ctx context.Context, cmd *cobra.Command, bucketRaw string) error {
	var err error
	bucketURL, err := url.Parse(bucketRaw)
	if err != nil {
		return fmt.Errorf("GCS bucket %q is not a valid URL: %w", bucketRaw, err)
	}

	if bucketURL.Scheme != "gs" {
		return fmt.Errorf("GCS bucket %q should have gs:// scheme", bucketRaw)
	}

	if bucketURL.Host == "" {
		return fmt.Errorf("GCS bucket %q should have a name", bucketRaw)
	}

	bucketName := bucketURL.Host
	objectPrefix := strings.TrimPrefix(bucketURL.Path, "/")
	objectPrefix = strings.TrimPrefix(objectPrefix, "/")

	return processStream(ctx, cmd, bucketName, FileSequence{
		Tag: fmt.Sprintf("gcs matching %q", objectPrefix),
		List: func(ctx context.Context, count int) iter.Seq2[object, error] {
			return listFiles(ctx, cmd, bucketName, objectPrefix, count)
		},
	})
}

func processFileList(ctx context.Context, cmd *cobra.Command, filename string) error {
	fileURLs, err := readFileURLsFromFile(filename)
	if err != nil {
		return fmt.Errorf("unable to read file URLs from file %q: %w", filename, err)
	}

	// Group files by bucket for efficient processing
	bucketFiles := make(map[string][]string)

	for _, fileURL := range fileURLs {
		parsedURL, err := url.Parse(fileURL)
		if err != nil {
			return fmt.Errorf("invalid GCS file URL %q: %w", fileURL, err)
		}

		if parsedURL.Scheme != "gs" {
			return fmt.Errorf("file URL %q should have gs:// scheme", fileURL)
		}

		if parsedURL.Host == "" {
			return fmt.Errorf("file URL %q should have a bucket name", fileURL)
		}

		bucketName := parsedURL.Host
		objectPath := strings.TrimPrefix(parsedURL.Path, "/")

		if objectPath == "" {
			return fmt.Errorf("file URL %q should specify a file path", fileURL)
		}

		bucketFiles[bucketName] = append(bucketFiles[bucketName], objectPath)
	}

	allVersions := sflags.MustGetBool(cmd, "all-versions")

	for bucketName, files := range bucketFiles {
		err := processStream(ctx, cmd, bucketName, FileSequence{
			Tag: fmt.Sprintf("file list from %q", filename),
			List: func(ctx context.Context, count int) iter.Seq2[object, error] {
				if allVersions {
					return listFileVersions(ctx, cmd, bucketName, files, count)
				}

				return func(yield func(object, error) bool) {
					for i := 0; i < min(count, len(files)); i++ {
						if !yield(object{name: files[i]}, ctx.Err()) {
							break
						}
					}
				}
			},
		})
		if err != nil {
			return fmt.Errorf("unable to process file list for bucket %q: %w", bucketName, err)
		}
	}

	return nil
}

type job struct {
	file   object
	bucket *storage.BucketHandle
}

func worker(ctx context.Context, cmd *cobra.Command, abort context.CancelCauseFunc, stats *deleteStats, jobs <-chan job) {
	for j := range jobs {
		// Once aborted, drain remaining jobs without touching them.
		if ctx.Err() != nil {
			continue
		}

		err := deleteFile(ctx, cmd, j.bucket, j.file)
		if err != nil && !isPermissionDenied(err) {
			zlog.Info("retrying file", zap.Stringer("file", j.file), zap.Error(err))
			err = deleteFile(ctx, cmd, j.bucket, j.file)
		}

		if err == nil {
			stats.deleted.Add(1)
			continue
		}

		// Permission errors apply to every object of the bucket, no point continuing.
		if isPermissionDenied(err) {
			stats.failed.Add(1)
			abort(fmt.Errorf("permission denied deleting %s: %w", j.file, err))
			continue
		}

		// Delete calls cut short by an abort are not real failures.
		if ctx.Err() != nil {
			continue
		}

		stats.failed.Add(1)
		fmt.Fprintf(os.Stderr, "Failed to delete %s: %s\n", j.file, err)
	}
}

func isPermissionDenied(err error) bool {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == http.StatusForbidden || apiErr.Code == http.StatusUnauthorized
	}

	return false
}

// listFiles lists objects within specified bucket. With --all-versions, every
// generation of each object is listed, each with its generation set.
func listFiles(ctx context.Context, cmd *cobra.Command, bucketName string, prefix string, limit int) iter.Seq2[object, error] {
	allVersions := sflags.MustGetBool(cmd, "all-versions")

	zlog.Info("Listing files from bucket", zap.String("prefix", prefix), zap.Bool("all_versions", allVersions))
	it := createBucketHandle(cmd, bucketName).Objects(ctx, &storage.Query{
		Prefix:   prefix,
		Versions: allVersions,
	})

	return func(yield func(object, error) bool) {
		count := 0
		for {
			if limit != -1 && count > limit {
				return
			}

			obj := object{}
			attrs, err := it.Next()
			if err == iterator.Done {
				break
			}

			if err == nil {
				obj.name = attrs.Name
				if allVersions {
					obj.generation = attrs.Generation
				}
			} else {
				err = fmt.Errorf("getting next object from bucket %q: %w", bucketName, err)
			}

			if !yield(obj, err) {
				break
			}

			count++
		}
	}
}

// listFileVersions lists every generation of the exact objects in files.
func listFileVersions(ctx context.Context, cmd *cobra.Command, bucketName string, files []string, limit int) iter.Seq2[object, error] {
	return func(yield func(object, error) bool) {
		count := 0
		for _, file := range files {
			for obj, err := range listFiles(ctx, cmd, bucketName, file, Unlimited) {
				if err == nil && obj.name != file {
					continue
				}

				if count >= limit || !yield(obj, err) {
					return
				}

				count++
			}
		}
	}
}

func deleteFile(ctx context.Context, cmd *cobra.Command, bucket *storage.BucketHandle, obj object) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second*5)
	defer cancel()

	o := bucket.Object(obj.name)
	if obj.generation != 0 {
		o = o.Generation(obj.generation)
	}

	dryRun := sflags.MustGetBool(cmd, "dry-run")

	if dryRun {
		fmt.Println("Would delete " + obj.String())
	} else {
		if err := o.Delete(ctx); err != nil {
			return fmt.Errorf("Object(%q).Delete: %w", obj, err)
		}
	}

	return nil
}

func looksLikeFilename(arg string) bool {
	// Check if it's a valid file path that exists
	_, err := os.Stat(arg)
	return err == nil
}

func readFileURLsFromFile(filename string) ([]string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("unable to open file %q: %w", filename, err)
	}
	defer file.Close()

	var fileURLs []string
	scanner := bufio.NewScanner(file)
	lineNum := 0

	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		if !strings.HasPrefix(line, "gs://") {
			return nil, fmt.Errorf("line %d in file %q does not start with gs://: %q", lineNum, filename, line)
		}

		fileURLs = append(fileURLs, line)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading file %q: %w", filename, err)
	}

	if len(fileURLs) == 0 {
		return nil, fmt.Errorf("no valid gs:// file URLs found in file %q", filename)
	}

	return fileURLs, nil
}

func createBucketHandle(cmd *cobra.Command, bucketName string) *storage.BucketHandle {
	project := sflags.MustGetString(cmd, "project")

	if project == "" {
		return client.Bucket(bucketName)
	}

	zlog.Debug("Using project", zap.String("project", project))
	return client.Bucket(bucketName).UserProject(project)
}
