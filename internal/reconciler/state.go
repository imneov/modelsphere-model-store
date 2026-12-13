package reconciler

import (
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/modelsphere/model-store/api/v1alpha1"
	"github.com/modelsphere/model-store/internal/downloader"
	"github.com/modelsphere/model-store/internal/scanner"
	"github.com/modelsphere/model-store/pkg/labelkey"
)

// MergedState is the reconciled view used to patch Node labels and update NodeModel.status.
type MergedState struct {
	DesiredLabels map[string]string // full label key -> state value
	Status        v1alpha1.NodeModelStatus
}

// MergeState combines local disk observations with active/failed downloader jobs
// into desired Node labels and a NodeModelStatus projection.
func MergeState(
	nodeName string,
	labelPrefix string,
	diskSnap scanner.Snapshot,
	jobs map[string]downloader.JobSnapshot,
	now time.Time,
) MergedState {
	if now.IsZero() {
		now = time.Now()
	}

	keysSet := make(map[string]struct{}, len(diskSnap.Models)+len(jobs))
	for k := range diskSnap.Models {
		keysSet[k] = struct{}{}
	}
	for k := range jobs {
		keysSet[k] = struct{}{}
	}

	keys := make([]string, 0, len(keysSet))
	for k := range keysSet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	desiredLabels := make(map[string]string, len(keys))
	entries := make([]v1alpha1.NodeModelEntry, 0, len(keys))
	readyCount := 0
	downloadingCount := 0

	for _, k := range keys {
		dm, hasDisk := diskSnap.Models[k]
		job, hasJob := jobs[k]

		var entry v1alpha1.NodeModelEntry
		switch {
		// Failed deletion keeps its intent and error visible even if weights remain.
		case hasDisk && dm.State == v1alpha1.StateDeleting:
			entry = entryFromDisk(dm, now)

		// Disk ready wins over download state (e.g. promotion just finished).
		case hasDisk && dm.State == v1alpha1.StateReady:
			entry = entryFromDisk(dm, now)
			if hasJob && job.SourceURI != "" {
				entry.Source = job.SourceURI
				entry.Revision = job.Revision
			}

		// Active download/queued job takes precedence over incomplete/absent disk state.
		case hasJob && (job.State == v1alpha1.StatePending || job.State == v1alpha1.StateDownloading):
			entry = entryFromJob(job)
			if hasDisk && entry.FullPath == "" {
				entry.RelPath = dm.RelPath
				entry.RootDir = dm.RootDir
				entry.FullPath = dm.FullPath
				entry.Name = dm.Name
			}

		// Failed download surfaces failure reason until retried (set pending) or cleared.
		case hasJob && job.State == v1alpha1.StateFailed:
			entry = entryFromJob(job)
			if hasDisk {
				entry.SizeBytes = dm.SizeBytes
				entry.FileCount = dm.FileCount
				if entry.FullPath == "" {
					entry.RelPath = dm.RelPath
					entry.RootDir = dm.RootDir
					entry.FullPath = dm.FullPath
					entry.Name = dm.Name
				}
			}

		case hasDisk:
			entry = entryFromDisk(dm, now)

		default:
			continue
		}

		if entry.State == v1alpha1.StateReady {
			readyCount++
		}
		if entry.State == v1alpha1.StateDownloading || entry.State == v1alpha1.StatePending {
			downloadingCount++
		}

		entry.File = v1alpha1.FileStatus{State: "absent"}
		if hasDisk {
			entry.File = v1alpha1.FileStatus{State: string(dm.State), Message: dm.Message}
		}
		desiredLabels[labelkey.FullKey(labelPrefix, k)] = string(entry.State)
		entries = append(entries, entry)
	}

	syncTime := metav1.NewTime(now.UTC())
	return MergedState{
		DesiredLabels: desiredLabels,
		Status: v1alpha1.NodeModelStatus{
			NodeName:         nodeName,
			LastSyncTime:     &syncTime,
			TotalCount:       len(entries),
			ReadyCount:       readyCount,
			DownloadingCount: downloadingCount,
			Disks:            diskSnap.Disks,
			Models:           entries,
		},
	}
}

func entryFromDisk(dm scanner.DiskModel, now time.Time) v1alpha1.NodeModelEntry {
	source := "local"
	if dm.Format == "local-registered" {
		source = "local-registered"
	}
	return v1alpha1.NodeModelEntry{
		Key:          dm.Key,
		Name:         dm.Name,
		RelPath:      dm.RelPath,
		RootDir:      dm.RootDir,
		FullPath:     dm.FullPath,
		State:        dm.State,
		Source:       source,
		Format:       dm.Format,
		SizeBytes:    dm.SizeBytes,
		FileCount:    dm.FileCount,
		Message:      dm.Message,
		LastModified: v1alpha1.MetaTimePtr(dm.LastModified),
		UpdatedAt:    v1alpha1.MetaTimePtr(now),
	}
}

func entryFromJob(job downloader.JobSnapshot) v1alpha1.NodeModelEntry {
	name := job.RelPath
	if name == "" {
		name = job.Key
	}
	return v1alpha1.NodeModelEntry{
		Key:             job.Key,
		Name:            name,
		RelPath:         job.RelPath,
		RootDir:         job.RootDir,
		FullPath:        job.FullPath,
		State:           job.State,
		Source:          job.SourceURI,
		Revision:        job.Revision,
		DownloadedBytes: job.DownloadedBytes,
		ExpectedBytes:   job.ExpectedBytes,
		Message:         job.Message,
		UpdatedAt:       v1alpha1.MetaTimePtr(job.UpdatedAt),
	}
}
