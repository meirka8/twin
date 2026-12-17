package main

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

// benchFiles is a listing of n entries with names like a real directory's: words, numbers
// and extensions, some folders, sizes and times all over.
func benchFiles(n int) []file {
	r := rand.New(rand.NewPCG(1, 2))
	words := []string{"report", "IMG_", "photo", "Notes", "main", "readme", "data", "файл", "שלום", "build"}
	exts := []string{".go", ".txt", ".jpg", ".md", "", ".tar.gz", ".JPG"}
	files := make([]file, n)
	for i := range files {
		name := fmt.Sprintf("%s%d%s", words[r.IntN(len(words))], r.IntN(100000), exts[r.IntN(len(exts))])
		files[i] = file{Name: name, Path: "/d/" + name, Size: r.Int64N(1 << 30), IsDir: r.IntN(10) == 0,
			ModTime: time.Unix(r.Int64N(1<<31), 0)}
	}
	return files
}

func BenchmarkSortFiles100k(b *testing.B) {
	files := benchFiles(100_000)
	for _, key := range []sortKey{sortName, sortExt, sortTime, sortSize} {
		b.Run(sortKeyNames[key], func(b *testing.B) {
			spec := defaultSort
			spec.key = key
			for b.Loop() {
				sortFiles(files, spec)
			}
		})
	}
}

func BenchmarkArrange100k(b *testing.B) {
	p := newPane(0, localFS{}, "/d")
	p.all = sortFiles(benchFiles(100_000), defaultSort)
	p.filter.SetValue("*.JPG")
	p.hideHidden = true
	for b.Loop() {
		p.arrange()
	}
}
