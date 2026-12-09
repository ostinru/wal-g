package greenplum

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/wal-g/wal-g/internal"
	conf "github.com/wal-g/wal-g/internal/config"
	"github.com/wal-g/wal-g/internal/databases/postgres"
	"github.com/wal-g/wal-g/pkg/storages/memory"
	"github.com/wal-g/wal-g/pkg/storages/storage"
	"github.com/wal-g/wal-g/utility"
)

type preflightObservedFolder struct {
	storage.Folder
	writes       *atomic.Int64
	unreadable   string
	failDeleteIn string
}

func (f preflightObservedFolder) GetSubFolder(n string) storage.Folder {
	f.Folder = f.Folder.GetSubFolder(n)
	return f
}
func (f preflightObservedFolder) DeleteObjects(ctx context.Context, objects []storage.Object) error {
	f.writes.Add(1)
	if f.failDeleteIn != "" && strings.HasPrefix(f.GetPath(), f.failDeleteIn) {
		return errors.New("injected segment deletion failure")
	}
	return f.Folder.DeleteObjects(ctx, objects)
}
func (f preflightObservedFolder) PutObject(ctx context.Context, key string, r io.Reader) error {
	f.writes.Add(1)
	return f.Folder.PutObject(ctx, key, r)
}
func (f preflightObservedFolder) ReadObject(ctx context.Context, key string) (io.ReadCloser, error) {
	if f.unreadable != "" && strings.Contains(f.GetPath()+key, f.unreadable) {
		return nil, errors.New("GET 500")
	}
	return f.Folder.ReadObject(ctx, key)
}

func preflightClusterFixture(t *testing.T) storage.Folder {
	t.Helper()
	now := time.Unix(100, 0)
	root := memory.NewFolder("", memory.NewKVS(memory.WithCustomTime(func() time.Time { now = now.Add(time.Second); return now })))
	for i, name := range []string{"backup_1", "backup_2"} {
		s := BackupSentinelDto{StartTime: time.Unix(int64(i+1), 0), FinishTime: time.Unix(int64(i+2), 0)}
		pgName := []string{firstSegBackup, secondSegBackup}[i]
		for id := 0; id < 2; id++ {
			identity := fmt.Sprintf("backup-%d-segment-%d", i, id)
			s.Segments = append(s.Segments, SegmentMetadata{ContentID: id, BackupID: identity, BackupName: pgName})
			base := root.GetSubFolder(FormatSegmentStoragePrefix(id)).GetSubFolder(utility.BaseBackupPath)
			start, end := postgres.LSN(i+1), postgres.LSN(i+2)
			require.NoError(t, internal.UploadDto(t.Context(), base, postgres.BackupSentinelDto{BackupStartLSN: &start, BackupFinishLSN: &end}, pgName+utility.SentinelSuffix))
			require.NoError(t, internal.UploadDto(t.Context(), base, postgres.ExtendedMetadataDto{StartTime: s.StartTime, FinishTime: s.FinishTime, StartLsn: start, FinishLsn: end, UserData: NewSegmentUserDataFromID(identity)}, pgName+"/metadata.json"))
			require.NoError(t, base.PutObject(t.Context(), pgName+"/payload", strings.NewReader("payload")))
			for _, manifest := range []string{"ao_files_metadata.json", "pax_files_metadata.json"} {
				require.NoError(t, base.PutObject(t.Context(), pgName+"/"+manifest, strings.NewReader(`{"Files":{}}`)))
			}
		}
		require.NoError(t, internal.UploadDto(t.Context(), root.GetSubFolder(utility.BaseBackupPath), s, name+utility.SentinelSuffix))
	}
	return root
}

func TestOrdinaryDeletePreflightsAllSegments(t *testing.T) {
	temporary := t.TempDir()
	t.Setenv("TMPDIR", temporary)
	old := viper.Get(conf.GPDeleteConcurrency)
	defer viper.Set(conf.GPDeleteConcurrency, old)
	for _, concurrency := range []int{1, 2} {
		viper.Set(conf.GPDeleteConcurrency, concurrency)
		for _, kind := range []SegDeleteType{SegDeleteTarget, SegDeleteBefore} {
			for _, damage := range []string{"missing", "malformed", "unreadable"} {
				for _, confirmed := range []bool{false, true} {
					t.Run(fmt.Sprintf("%d/%d/%s/%t", concurrency, kind, damage, confirmed), func(t *testing.T) {
						root := preflightClusterFixture(t)
						key := path.Join(FormatSegmentStoragePrefix(1), utility.BaseBackupPath, secondSegBackup, "ao_files_metadata.json")
						switch damage {
						case "missing":
							require.NoError(t, root.DeleteObjects(t.Context(), []storage.Object{storage.NewLocalObject(key, time.Time{}, 0)}))
						case "malformed":
							require.NoError(t, root.PutObject(t.Context(), key, strings.NewReader("broken")))
						}
						var writes atomic.Int64
						observed := preflightObservedFolder{Folder: root, writes: &writes}
						if damage == "unreadable" {
							observed.unreadable = key
						}
						h, err := NewDeleteHandler(t.Context(), observed, DeleteArgs{Confirmed: confirmed, Force: true})
						require.NoError(t, err)
						targetName := "backup_1"
						if kind == SegDeleteBefore {
							targetName = "backup_2"
						}
						target, err := h.FindTargetByName(targetName)
						require.NoError(t, err)
						err = h.dispatchDeleteCmd(t.Context(), target, kind)
						require.Error(t, err)
						require.Zero(t, writes.Load(), "preflight must stop the entire command before any storage writes")
						entries, readErr := os.ReadDir(temporary)
						require.NoError(t, readErr)
						require.Empty(t, entries, "failed preparation must close and remove every temporary inventory")
						exists, err := root.GetSubFolder(FormatSegmentStoragePrefix(0)).GetSubFolder(utility.BaseBackupPath).Exists(t.Context(), firstSegBackup+utility.SentinelSuffix)
						require.NoError(t, err)
						require.True(t, exists)
					})
				}
			}
		}
	}
}

func TestOrdinaryDeleteExecutesPreparedSegments(t *testing.T) {
	old := viper.Get(conf.GPDeleteConcurrency)
	viper.Set(conf.GPDeleteConcurrency, 2)
	defer viper.Set(conf.GPDeleteConcurrency, old)
	for _, kind := range []SegDeleteType{SegDeleteTarget, SegDeleteBefore} {
		for _, confirmed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%t", kind, confirmed), func(t *testing.T) {
				root := preflightClusterFixture(t)
				h, err := NewDeleteHandler(t.Context(), root, DeleteArgs{Confirmed: confirmed})
				require.NoError(t, err)
				name := "backup_1"
				if kind == SegDeleteBefore {
					name = "backup_2"
				}
				target, err := h.FindTargetByName(name)
				require.NoError(t, err)
				require.NoError(t, h.dispatchDeleteCmd(t.Context(), target, kind))
				for id := 0; id < 2; id++ {
					base := root.GetSubFolder(FormatSegmentStoragePrefix(id)).GetSubFolder(utility.BaseBackupPath)
					exists, err := base.Exists(t.Context(), firstSegBackup+"/payload")
					require.NoError(t, err)
					require.Equal(t, !confirmed, exists)
					exists, err = base.Exists(t.Context(), secondSegBackup+utility.SentinelSuffix)
					require.NoError(t, err)
					require.True(t, exists)
				}
			})
		}
	}
}

func TestSegmentProtectionEmptyCatalogAndMissingMapping(t *testing.T) {
	root := memory.NewFolder("", memory.NewKVS())
	_, err := NewSegDeleteHandler(t.Context(), root, 0, DeleteArgs{}, SegDeleteTarget)
	require.NoError(t, err)
	populated := preflightClusterFixture(t)
	base := populated.GetSubFolder(FormatSegmentStoragePrefix(0)).GetSubFolder(utility.BaseBackupPath)
	require.NoError(t, base.DeleteObjects(t.Context(), []storage.Object{storage.NewLocalObject(firstSegBackup+utility.SentinelSuffix, time.Time{}, 0)}))
	_, err = NewSegDeleteHandler(t.Context(), populated, 0, DeleteArgs{}, SegDeleteTarget)
	require.ErrorContains(t, err, "missing mapped segment backup")
}

func TestDeleteTargetSegmentMapping(t *testing.T) {
	for _, tc := range []struct {
		name      string
		userData  map[string]string
		legacy    bool
		wantError string
	}{
		{name: "recorded name", userData: map[string]string{"id": "backup-0-segment-1", "label": "old"}},
		{name: "legacy ID", userData: map[string]string{"id": "backup-0-segment-1"}, legacy: true},
		{name: "conflicting ID", userData: map[string]string{"id": "other"}, wantError: "conflicting segment name/ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := preflightClusterFixture(t)
			clusterBase := root.GetSubFolder(utility.BaseBackupPath)
			if tc.legacy {
				key := "backup_1" + utility.SentinelSuffix
				var sentinel BackupSentinelDto
				require.NoError(t, internal.FetchDto(t.Context(), clusterBase, &sentinel, key))
				sentinel.Segments[1].BackupName = ""
				require.NoError(t, internal.UploadDto(t.Context(), clusterBase, sentinel, key))
			}
			base := root.GetSubFolder(FormatSegmentStoragePrefix(1)).GetSubFolder(utility.BaseBackupPath)
			key := firstSegBackup + "/metadata.json"
			var meta postgres.ExtendedMetadataDto
			require.NoError(t, internal.FetchDto(t.Context(), base, &meta, key))
			meta.UserData = tc.userData
			require.NoError(t, internal.UploadDto(t.Context(), base, meta, key))

			var writes atomic.Int64
			h, err := NewDeleteHandler(t.Context(), preflightObservedFolder{Folder: root, writes: &writes}, DeleteArgs{Confirmed: true})
			require.NoError(t, err)
			target, err := h.FindTargetByName("backup_1")
			require.NoError(t, err)
			err = h.deleteTargetCopies(t.Context(), target)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Zero(t, writes.Load())
				return
			}
			require.NoError(t, err)
			for id := 0; id < 2; id++ {
				segment := root.GetSubFolder(FormatSegmentStoragePrefix(id)).GetSubFolder(utility.BaseBackupPath)
				for name, want := range map[string]bool{firstSegBackup: false, secondSegBackup: true} {
					exists, err := segment.Exists(t.Context(), name+utility.SentinelSuffix)
					require.NoError(t, err)
					require.Equal(t, want, exists)
				}
			}
			exists, err := clusterBase.Exists(t.Context(), "backup_1"+utility.SentinelSuffix)
			require.NoError(t, err)
			require.False(t, exists)
		})
	}
}

func TestDeleteTargetAlreadyAbsentSegment(t *testing.T) {
	for _, tc := range []struct {
		name      string
		target    string
		remainder string
		force     bool
		wantError string
	}{
		{name: "strict target", target: "backup_1", wantError: "missing mapped segment backup"},
		{name: "retry after segment deletion", target: "backup_1", force: true},
		{name: "missing segment of survivor", target: "backup_2", force: true, wantError: "missing mapped segment backup"},
		{name: "unpublished payload", target: "backup_1", force: true, remainder: firstSegBackup + "/tar_partitions/part", wantError: "payload"},
		{name: "remaining journal", target: "backup_1", force: true, remainder: internal.JournalPrefix + firstSegBackup, wantError: "journal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root := preflightClusterFixture(t)
			base := root.GetSubFolder(FormatSegmentStoragePrefix(0)).GetSubFolder(utility.BaseBackupPath)
			for _, key := range []string{firstSegBackup + utility.SentinelSuffix, firstSegBackup + "/payload",
				firstSegBackup + "/metadata.json", firstSegBackup + "/ao_files_metadata.json", firstSegBackup + "/pax_files_metadata.json"} {
				require.NoError(t, base.DeleteObjects(ctx, []storage.Object{storage.NewLocalObject(key, time.Time{}, 0)}))
			}
			if tc.remainder != "" {
				require.NoError(t, base.PutObject(ctx, tc.remainder, strings.NewReader("")))
			}
			var writes atomic.Int64
			h, err := NewDeleteHandler(ctx, preflightObservedFolder{Folder: root, writes: &writes}, DeleteArgs{Confirmed: true, Force: tc.force})
			require.NoError(t, err)
			target, err := h.FindTargetByName(tc.target)
			require.NoError(t, err)
			err = h.deleteTargetCopies(ctx, target)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				require.Zero(t, writes.Load())
				return
			}
			require.NoError(t, err)
			clusterBase := root.GetSubFolder(utility.BaseBackupPath)
			for cluster, want := range map[string]bool{"backup_1": false, "backup_2": true} {
				exists, err := clusterBase.Exists(ctx, cluster+utility.SentinelSuffix)
				require.NoError(t, err)
				require.Equal(t, want, exists)
			}
			for id := 0; id < 2; id++ {
				base := root.GetSubFolder(FormatSegmentStoragePrefix(id)).GetSubFolder(utility.BaseBackupPath)
				for name, want := range map[string]bool{firstSegBackup: false, secondSegBackup: true} {
					exists, err := base.Exists(ctx, name+"/payload")
					require.NoError(t, err)
					require.Equal(t, want, exists)
				}
			}
		})
	}
}

func TestForceDeleteRetryAfterSegmentDeletion(t *testing.T) {
	// Complete segment 0 before injecting the error on segment 1.
	old := viper.Get(conf.GPDeleteConcurrency)
	viper.Set(conf.GPDeleteConcurrency, 1)
	t.Cleanup(func() { viper.Set(conf.GPDeleteConcurrency, old) })
	ctx := t.Context()
	root := preflightClusterFixture(t)
	run := func(folder storage.Folder) error {
		t.Helper()
		h, err := NewDeleteHandler(ctx, folder, DeleteArgs{Confirmed: true, Force: true})
		require.NoError(t, err)
		target, err := h.FindTargetByName("backup_1")
		require.NoError(t, err)
		return h.deleteTargetCopies(ctx, target)
	}
	checkObject := func(folder storage.Folder, key string, want bool) {
		t.Helper()
		exists, err := folder.Exists(ctx, key)
		require.NoError(t, err)
		require.Equal(t, want, exists, "%s%s", folder.GetPath(), key)
	}
	cluster := root.GetSubFolder(utility.BaseBackupPath)
	seg0 := root.GetSubFolder(FormatSegmentStoragePrefix(0)).GetSubFolder(utility.BaseBackupPath)
	seg1 := root.GetSubFolder(FormatSegmentStoragePrefix(1)).GetSubFolder(utility.BaseBackupPath)

	var writes atomic.Int64
	err := run(preflightObservedFolder{Folder: root, writes: &writes, failDeleteIn: FormatSegmentStoragePrefix(1) + "/"})
	require.ErrorContains(t, err, "injected segment deletion failure")
	checkObject(cluster, "backup_1"+utility.SentinelSuffix, true)
	checkObject(seg0, firstSegBackup+utility.SentinelSuffix, false)
	checkObject(seg0, firstSegBackup+"/payload", false)
	checkObject(seg1, firstSegBackup+utility.SentinelSuffix, true)
	checkObject(seg1, firstSegBackup+"/payload", true)

	require.NoError(t, run(root))
	checkObject(cluster, "backup_1"+utility.SentinelSuffix, false)
	checkObject(cluster, "backup_2"+utility.SentinelSuffix, true)
	for _, segment := range []storage.Folder{seg0, seg1} {
		checkObject(segment, firstSegBackup+utility.SentinelSuffix, false)
		checkObject(segment, firstSegBackup+"/payload", false)
		checkObject(segment, secondSegBackup+utility.SentinelSuffix, true)
		checkObject(segment, secondSegBackup+"/payload", true)
	}
}
