package db

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenReadOnlyConcurrentWithActiveWriterAndNoFlock(t *testing.T) {
	dir := t.TempDir()

	// 1. Live writer opens DB (holds exclusive codegraph.lock and WAL mode).
	writer, err := Open(dir)
	if err != nil {
		t.Fatalf("writer Open: %v", err)
	}
	defer writer.Close()

	// Insert a fact while writer holds the lock.
	_, err = writer.InsertFactSupersedingContext(context.Background(), &Fact{
		TargetFile:  "main.go",
		Content:     "written while daemon active",
		ContentHash: "hash-1",
		Status:      "active",
	}, 0)
	if err != nil {
		t.Fatalf("writer insert: %v", err)
	}

	// 2. OpenReadOnly must succeed WITHOUT ErrIndexInUse while writer holds flock!
	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("OpenReadOnly while writer active failed: %v", err)
	}
	defer ro.Close()
	if !ro.ReadOnly() {
		t.Fatal("expected ReadOnly() == true")
	}

	facts, err := ro.SearchFactsContext(context.Background(), "daemon active", "", "", "active", 10)
	if err != nil {
		t.Fatalf("ro SearchFactsContext: %v", err)
	}
	if len(facts) != 1 || facts[0].Content != "written while daemon active" {
		t.Fatalf("unexpected facts from ro: %+v", facts)
	}

	// 3. Writes through the read-only handle must fail cleanly.
	if _, err := ro.InsertFactSupersedingContext(context.Background(), &Fact{
		TargetFile:  "main.go",
		Content:     "must fail",
		ContentHash: "hash-ro",
		Status:      "active",
	}, 0); err == nil {
		t.Fatal("expected write via OpenReadOnly to fail")
	}

	// 4. Reverse direction: close writer, keep ro open, then open a NEW writer!
	//    Because ro never acquired codegraph.lock, the new writer must succeed immediately.
	if err := writer.Close(); err != nil {
		t.Fatalf("writer close: %v", err)
	}
	writer2, err := Open(dir)
	if err != nil {
		t.Fatalf("second writer Open failed while OpenReadOnly handle active (flock leak?): %v", err)
	}
	defer writer2.Close()

	_, err = writer2.InsertFactSupersedingContext(context.Background(), &Fact{
		TargetFile:  "main.go",
		Content:     "written by second writer",
		ContentHash: "hash-2",
		Status:      "active",
	}, 0)
	if err != nil {
		t.Fatalf("writer2 insert: %v", err)
	}

	// Existing ro handle sees newly committed WAL row immediately.
	facts2, err := ro.SearchFactsContext(context.Background(), "second writer", "", "", "active", 10)
	if err != nil {
		t.Fatalf("ro SearchFactsContext after writer2: %v", err)
	}
	if len(facts2) != 1 || facts2[0].Content != "written by second writer" {
		t.Fatalf("ro did not see writer2 commit: %+v", facts2)
	}
}

func TestOpenReadOnlyRefusesMissingAndSymlink(t *testing.T) {
	// Missing .codegraph must fail without creating it.
	missing := t.TempDir()
	if _, err := OpenReadOnly(missing); err == nil {
		t.Fatal("OpenReadOnly must fail when .codegraph does not exist")
	}
	if _, err := os.Lstat(filepath.Join(missing, ".codegraph")); !os.IsNotExist(err) {
		t.Fatalf("OpenReadOnly must not create .codegraph, got err=%v", err)
	}

	// Symlinked .codegraph must be rejected.
	realProj := t.TempDir()
	w, err := Open(realProj)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	symProj := t.TempDir()
	if err := os.Symlink(filepath.Join(realProj, ".codegraph"), filepath.Join(symProj, ".codegraph")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := OpenReadOnly(symProj); err == nil {
		t.Fatal("OpenReadOnly must refuse symlinked .codegraph")
	}
}
