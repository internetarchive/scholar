package fccmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"runtime/pprof"
	"strings"
	"syscall"

	"git.archive.org/webgroup/scholar/trawler/fcdump"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// Version is set by main so the dump manifest can record it.
var Version = "dev"

var dumpOpts = fcdump.DefaultOptions()
var dumpTypes string
var dumpDSN string
var dumpCPUProfile string

var dumpCmd = &cobra.Command{
	Use:   "dump",
	Short: "Write zstd-compressed NDJSON dumps of fatcat entities from the database",
	Long: `Reads fatcat2's Postgres database directly (meant for a read replica) and
writes one <type>s.ndjson.zst file per entity type into --out-dir, plus a
manifest.json. Each line is shaped like the fatcat2 API's response for that
entity, except that a file's releases are given as {"id": ...} only. Hidden
entities are left out.

Each table is exported with COPY in ctid-range chunks (sequential reads, short
statements), sorted locally with GNU sort, and the sorted tables are merged
into entities. Intermediate files go in --work-dir, which needs room for
roughly the largest family's exported tables several times over (hundreds of
GB for releases). The dump is best-effort, not a point-in-time snapshot.

Rerunning with the same --work-dir resumes: exported chunks and sorted tables
are reused, and a type whose output file already exists is skipped.

Needs GNU sort and zstd on PATH. The database is taken from --dsn or the
fatcat2.db.dsn config key. Leave the password out of the DSN; it is read from
~/.pgpass (or $PGPASSFILE).

See docs/plans/fcdump.md.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		dsn := dumpDSN
		if dsn == "" {
			dsn = viper.GetString("fatcat2.db.dsn")
		}
		if dsn == "" {
			return fmt.Errorf("no database: pass --dsn or set fatcat2.db.dsn in config")
		}

		if dumpTypes != "" {
			dumpOpts.Types = strings.Split(dumpTypes, ",")
		}
		dumpOpts.Version = Version
		if err := fcdump.CheckTools(dumpOpts); err != nil {
			return err
		}
		// The dump allocates a lot of short-lived garbage per row but holds
		// little live data, so collecting less often is cheap in memory and
		// saves a good share of CPU on a small VM.
		debug.SetGCPercent(400)

		if dumpCPUProfile != "" {
			pf, err := os.Create(dumpCPUProfile)
			if err != nil {
				return err
			}
			defer pf.Close()
			if err := pprof.StartCPUProfile(pf); err != nil {
				return err
			}
			defer pprof.StopCPUProfile()
		}

		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			return fmt.Errorf("bad dsn: %w", err)
		}
		cfg.MaxConns = int32(max(dumpOpts.Parallel, 1))
		cfg.ConnConfig.RuntimeParams["application_name"] = "trawler-fcdump"
		// The COPY queries' cost estimates are high enough to trigger JIT,
		// which only adds compile time to plain sequential scans.
		cfg.ConnConfig.RuntimeParams["jit"] = "off"

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		db, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			return fmt.Errorf("connect: %w", err)
		}
		defer db.Close()
		if err := db.Ping(ctx); err != nil {
			return fmt.Errorf("connect: %w", err)
		}

		return fcdump.Dump(ctx, db, dumpOpts)
	},
}

func init() {
	f := dumpCmd.Flags()
	f.StringVar(&dumpOpts.OutDir, "out-dir", "", "directory to write dump files into")
	f.StringVar(&dumpOpts.WorkDir, "work-dir", "", "directory for intermediate files (needs lots of space)")
	f.StringVar(&dumpTypes, "types", "",
		fmt.Sprintf("comma-separated entity types to dump (default all): %s",
			strings.Join(fcdump.TypeNames(), ",")))
	f.Int64Var(&dumpOpts.ChunkPages, "chunk-pages", dumpOpts.ChunkPages,
		"heap pages per COPY statement (8 KiB each)")
	f.IntVar(&dumpOpts.Parallel, "parallel", dumpOpts.Parallel,
		"chunks to export at once, one database connection each")
	f.StringVar(&dumpOpts.SortMem, "sort-mem", dumpOpts.SortMem, "memory for GNU sort (its -S)")
	f.IntVar(&dumpOpts.SortParallel, "sort-parallel", dumpOpts.SortParallel, "GNU sort threads")
	f.IntVar(&dumpOpts.SortBatchSize, "sort-batch-size", dumpOpts.SortBatchSize,
		"spill runs GNU sort merges at once (its --batch-size)")
	f.StringVar(&dumpOpts.SortCompress, "sort-compress", dumpOpts.SortCompress,
		`program GNU sort compresses its spill files with ("" for none)`)
	f.IntVar(&dumpOpts.ZstdLevel, "zstd-level", dumpOpts.ZstdLevel, "zstd compression level")
	f.BoolVar(&dumpOpts.KeepWork, "keep-work", false, "keep intermediate files after use")
	f.IntVar(&dumpOpts.MaxChunks, "max-chunks", 0,
		"export only the first N chunks of each table, for benchmarking (output is incomplete)")
	f.StringVar(&dumpDSN, "dsn", "", "postgres DSN; overrides fatcat2.db.dsn from config")
	f.StringVar(&dumpCPUProfile, "cpuprofile", "", "write a Go CPU profile to this file")
	f.MarkHidden("cpuprofile")
	dumpCmd.MarkFlagRequired("out-dir")
	dumpCmd.MarkFlagRequired("work-dir")

	Cmd.AddCommand(dumpCmd)
}
