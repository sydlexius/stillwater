package publish

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sydlexius/stillwater/internal/artist"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/platform"
)

// hb names a distinct image: the sha256 of one byte.
func hb(b byte) [32]byte { return sha256.Sum256([]byte{b}) }

func hbs(bs ...byte) [][32]byte {
	out := make([][32]byte, len(bs))
	for i, b := range bs {
		out[i] = hb(b)
	}
	return out
}

// lslots makes local slots; 0 is an unreadable (unknown) slot.
func lslots(bs ...byte) []localSlot {
	out := make([]localSlot, len(bs))
	for i, b := range bs {
		if b != 0 {
			out[i] = localSlot{hash: hb(b), ok: true}
		}
	}
	return out
}

func hset(bs ...byte) map[[32]byte]bool {
	m := map[[32]byte]bool{}
	for _, b := range bs {
		m[hb(b)] = true
	}
	return m
}

// TestDetectStaleTail drives the pure rules. Each row names the rule it pins
// and fails if that rule's check is removed.
func TestDetectStaleTail(t *testing.T) {
	// existing builds the entries another tier already plans.
	existing := func(index, survivor int) []redundantBackdrop {
		return []redundantBackdrop{{Index: index, Survivor: survivor, Tier: PruneTierPerceptual}}
	}
	cases := []struct {
		name      string
		in        staleTailInput
		wantIdx   []int
		unproven  int
		wantKept  int
		converged bool
	}{
		{"a proven tail slot is planned",
			staleTailInput{platform: hbs(1, 2, 3), local: lslots(1, 2), pushed: hset(1, 2, 3)}, []int{2}, 0, 0, true},
		{"rule 3: unproven bytes are counted, never planned",
			staleTailInput{platform: hbs(1, 2, 3, 9), local: lslots(1, 2), pushed: hset(3)}, []int{2}, 1, 0, true},
		{"rule 3: an empty ledger plans nothing",
			staleTailInput{platform: hbs(1, 2, 3), local: lslots(1, 2), pushed: hset()}, []int{}, 1, 0, true},
		{"rule 1: nothing beyond n, nothing planned",
			staleTailInput{platform: hbs(1, 2), local: lslots(1, 2), pushed: hset(1, 2)}, []int{}, 0, 0, true},
		{"rule 1: candidates come back descending",
			staleTailInput{platform: hbs(1, 2, 3, 4), local: lslots(1, 2), pushed: hset(3, 4)}, []int{3, 2}, 0, 0, true},
		// A copy of an in-range slot (2) and a tail copy of a local image (1): both
		// are local hashes, since a converged in-range slot equals a local file.
		{"rule 4: duplicates of local images are the exact tier's",
			staleTailInput{platform: hbs(1, 2, 2, 1), local: lslots(1, 2), pushed: hset(1, 2)}, []int{}, 0, 0, true},
		// #3175 review: files under another of the active or default names are local.
		{"rule 4: a file under another known naming is local",
			staleTailInput{platform: hbs(1, 2, 3), local: lslots(1), anyLocal: hset(2, 3), pushed: hset(2, 3)}, []int{}, 0, 0, true},
		{"rule 5: an index another tier claimed stays with that tier",
			staleTailInput{platform: hbs(1, 2, 3, 9), local: lslots(1, 2), pushed: hset(3), existing: existing(2, 0)}, []int{}, 1, 1, true},
		// Perceptual entry (slot 3) points at slot 2, which is a candidate: the
		// entry is dropped and its slot counted unproven (#3175 review).
		{"rule 5: an entry relying on a candidate as survivor is dropped",
			staleTailInput{platform: hbs(1, 2, 5, 6), local: lslots(1, 2), pushed: hset(5), existing: existing(3, 2)}, []int{2}, 1, 0, true},
		{"rule 2: an edited in-range slot gives none",
			staleTailInput{platform: hbs(1, 7, 3), local: lslots(1, 2), pushed: hset(3), existing: existing(2, 0)}, []int{}, 0, 1, false},
		{"rule 2: a short platform gives none",
			staleTailInput{platform: hbs(1), local: lslots(1, 2), pushed: hset(1, 2)}, []int{}, 0, 0, false},
		// An unreadable local slot is unknown: it still counts toward n and it
		// blocks convergence. Mutating either away plans slot 3 here.
		{"rules 1/2: a nil local slot raises n and blocks the target",
			staleTailInput{platform: hbs(1, 2, 3, 4), local: lslots(1, 2, 0), pushed: hset(3, 4)}, []int{}, 0, 0, false},
		{"no local slots is unknown, not everything-is-tail",
			staleTailInput{platform: hbs(1, 2), local: lslots(), pushed: hset(1, 2)}, []int{}, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectStaleTail(tc.in)
			idx := []int{}
			for _, c := range got.candidates {
				idx = append(idx, c.Index)
				if c.Tier != PruneTierStale || c.Survivor != -1 || c.Hash != tc.in.platform[c.Index] {
					t.Errorf("candidate %+v: want Tier stale, Survivor -1, Hash of the platform slot", c)
				}
			}
			if !reflect.DeepEqual(idx, tc.wantIdx) {
				t.Errorf("candidates = %v, want %v", idx, tc.wantIdx)
			}
			if got.unproven != tc.unproven || got.converged != tc.converged || len(got.kept) != tc.wantKept {
				t.Errorf("unproven %d converged %v kept %d, want %d %v %d",
					got.unproven, got.converged, len(got.kept), tc.unproven, tc.converged, tc.wantKept)
			}
		})
	}
}

// TestScanBackdrops_KeepsHashes: the scan hands the stale tier the hash of every
// slot it read, and an error returns nothing at all (no partial result).
func TestScanBackdrops_KeepsHashes(t *testing.T) {
	a, b := []byte("image a"), []byte("image b")
	fake := &fakeBackdropClient{backdrops: [][]byte{a, b, a}, failAt: -1, failDeleteAt: -1}
	scan, err := scanBackdrops(context.Background(), fake, "p1", perceptualPruneOpts{})
	want := [][32]byte{sha256.Sum256(a), sha256.Sum256(b), sha256.Sum256(a)}
	if err != nil || scan.total != 3 || !reflect.DeepEqual(scan.hashes, want) || len(scan.redundant) != 1 {
		t.Fatalf("scan %+v err %v, want 3 slots, their hashes and one redundant copy", scan, err)
	}
	// The perceptual path returns through a different statement; it keeps them too.
	pa, pb := fieldJPEG(t, 7, 1), fieldJPEG(t, 99, 1)
	pfake := &fakeBackdropClient{backdrops: [][]byte{pa, pb}, failAt: -1, failDeleteAt: -1}
	pscan, err := scanBackdrops(context.Background(), pfake, "p1", perceptualPruneOpts{Enabled: true})
	if err != nil || pscan.perceptualErr != nil || len(pscan.hashes) != 2 || pscan.hashes[1] != sha256.Sum256(pb) {
		t.Errorf("perceptual scan %+v err %v, want both hashes", pscan, err)
	}
	fake.failAt = 2
	scan, err = scanBackdrops(context.Background(), fake, "p1", perceptualPruneOpts{})
	if err == nil || scan.total != 0 || scan.hashes != nil || scan.redundant != nil {
		t.Errorf("mid-scan failure: scan %+v err %v, want the zero scan and an error", scan, err)
	}
}

// TestScanBackdrops_KeepsSizesAndFingerprints: the scan also hands back each
// slot's byte length and decoded fingerprint (width, height), so the read-only
// classification (#2882 S2b) shows what the scan computed instead of fetching
// again. An exact-only scan keeps the sizes but decodes nothing.
func TestScanBackdrops_KeepsSizesAndFingerprints(t *testing.T) {
	small, big := fieldJPEG(t, 7, 1), fieldJPEG(t, 99, 2)
	fake := &fakeBackdropClient{backdrops: [][]byte{small, big}, failAt: -1, failDeleteAt: -1}
	wantSizes := []int{len(small), len(big)}

	scan, err := scanBackdrops(context.Background(), fake, "p1", perceptualPruneOpts{Enabled: true})
	if err != nil || !reflect.DeepEqual(scan.sizes, wantSizes) || len(scan.fingerprints) != 2 {
		t.Fatalf("perceptual scan %+v err %v, want sizes %v and 2 fingerprints", scan, err, wantSizes)
	}
	for i, wantSide := range []int{64, 128} {
		fp := scan.fingerprints[i]
		if fp.index != i || fp.width != wantSide || fp.height != wantSide || fp.size != wantSizes[i] {
			t.Errorf("fingerprint %d = %+v, want index %d and a %dx%d image of %d bytes", i, fp, i, wantSide, wantSide, wantSizes[i])
		}
	}

	exact, err := scanBackdrops(context.Background(), fake, "p1", perceptualPruneOpts{})
	if err != nil || !reflect.DeepEqual(exact.sizes, wantSizes) || exact.fingerprints != nil {
		t.Errorf("exact-only scan %+v err %v, want sizes %v and no fingerprints", exact, err, wantSizes)
	}
}

// TestScopeValidate_StaleTailNeedsDryRun: the refusal is the scope's own, so
// every caller gets it.
func TestScopeValidate_StaleTailNeedsDryRun(t *testing.T) {
	if err := (PlatformBackdropPruneScope{ArtistID: "a1", StaleTail: true}).Validate(); !errors.Is(err, ErrStaleTailLiveUnsupported) {
		t.Errorf("live StaleTail: err = %v, want ErrStaleTailLiveUnsupported", err)
	}
	if err := (PlatformBackdropPruneScope{ArtistID: "a1", StaleTail: true, DryRun: true}).Validate(); err != nil {
		t.Errorf("dry-run StaleTail: err = %v, want nil", err)
	}
	if err := (PlatformBackdropPruneScope{ArtistID: "a1"}).Validate(); err != nil {
		t.Errorf("StaleTail unset, live: err = %v, want nil (behavior unchanged)", err)
	}
}

// profileFn answers GetActive.
type profileFn struct {
	p   *platform.Profile
	err error
}

func (f profileFn) GetActive(context.Context) (*platform.Profile, error) { return f.p, f.err }

// fanartRows are n existing, unprotected fanart rows (what the DB records), plus
// a locked row of another type, which must not matter to the fanart tier.
func fanartRows(n int) *fakeArtistImages {
	rows := make([]artist.ArtistImage, n, n+1)
	for i := range rows {
		rows[i] = artist.ArtistImage{ImageType: "fanart", SlotIndex: i, Exists: true}
	}
	rows = append(rows, artist.ArtistImage{ImageType: "thumb", Exists: true, Locked: true})
	return &fakeArtistImages{rows: rows}
}

// TestReadStaleLocal_CancelDuringFinalListingIsAnError: a context canceled while
// the last listing's files are hashed is an error matching context.Canceled,
// never an "unreadable local fanart" policy skip.
func TestReadStaleLocal_CancelDuringFinalListingIsAnError(t *testing.T) {
	dir := t.TempDir()
	for i, f := range []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg", "fanart4.jpg", "extra.jpg"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte{byte(i), 2}, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := New(Deps{Logger: silentLogger()})
	p.artistImages = fanartRows(4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, names, _ := p.staleFanartNames(ctx)
	calls := 0
	orig := discoverNamedFanart
	t.Cleanup(func() { discoverNamedFanart = orig })
	// The last listing returns a file that is not a slot (so it is hashed only
	// there) and cancels the context as it returns.
	discoverNamedFanart = func(context.Context, string, string) ([]string, error) {
		if calls++; calls < len(names) {
			return nil, nil
		}
		cancel()
		return []string{filepath.Join(dir, "extra.jpg")}, nil
	}
	_, _, _, err := p.readStaleLocal(ctx, &artist.Artist{ID: "a1", Path: dir}, 5)
	var skip *pruneSkipError
	if !errors.Is(err, context.Canceled) || errors.As(err, &skip) {
		t.Errorf("err = %v, want one matching context.Canceled and not a skip", err)
	}
}

// TestReadStaleLocal_StalledMountIsAnError: a stalled-read refusal (the mount
// stopped answering while the context is live) aborts the read as an error in
// BOTH hashing loops, not as "unreadable local fanart".
func TestReadStaleLocal_StalledMountIsAnError(t *testing.T) {
	for _, tc := range []struct{ name, fail string }{
		{"slot loop", "fanart2.jpg"},
		{"named-listing loop", "extra.jpg"}, // a file that is not a slot
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for i, f := range []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg", "fanart4.jpg", "extra.jpg"} {
				if err := os.WriteFile(filepath.Join(dir, f), []byte{byte(i), 3}, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			p := New(Deps{Logger: silentLogger()})
			p.artistImages = fanartRows(4)
			origHash, origList := hashLocalFanart, discoverNamedFanart
			t.Cleanup(func() { hashLocalFanart, discoverNamedFanart = origHash, origList })
			discoverNamedFanart = func(context.Context, string, string) ([]string, error) {
				return []string{filepath.Join(dir, "extra.jpg")}, nil
			}
			hashLocalFanart = func(ctx context.Context, path string, perceptual bool) (img.FileHashes, error) {
				if filepath.Base(path) == tc.fail {
					return img.FileHashes{}, fmt.Errorf("reading %s: %w", path, img.ErrTooManyStalledReads)
				}
				return origHash(ctx, path, perceptual)
			}
			_, _, _, err := p.readStaleLocal(context.Background(), &artist.Artist{ID: "a1", Path: dir}, 5)
			var skip *pruneSkipError
			if !errors.Is(err, img.ErrTooManyStalledReads) || errors.As(err, &skip) {
				t.Errorf("err = %v, want one matching ErrTooManyStalledReads and not a skip", err)
			}
		})
	}
}

// TestReadStaleLocal_SecondListingErrorIsAFailure: the per-name listings after
// the first can fail on their own; that must decline, not shrink the local set.
func TestReadStaleLocal_SecondListingErrorIsAFailure(t *testing.T) {
	dir := t.TempDir()
	for i, f := range []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg", "fanart4.jpg"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte{byte(i), 1}, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := New(Deps{Logger: silentLogger()})
	p.artistImages = fanartRows(4)
	a := &artist.Artist{ID: "a1", Path: dir}
	if _, _, _, err := p.readStaleLocal(context.Background(), a, 5); err != nil {
		t.Fatalf("precondition: the unmodified read failed: %v", err)
	}
	orig := discoverNamedFanart
	t.Cleanup(func() { discoverNamedFanart = orig })
	discoverNamedFanart = func(context.Context, string, string) ([]string, error) { return nil, errors.New("listing failed") }
	slots, anyLocal, _, err := p.readStaleLocal(context.Background(), a, 5)
	var skip *pruneSkipError
	if err == nil || errors.As(err, &skip) || slots != nil || anyLocal != nil {
		t.Errorf("err %v slots %v any %v: want a failure and no local set", err, slots, anyLocal)
	}
}

// TestReadStaleLocal pins what the local read hands the detection rules and when
// it declines. A decline is a *pruneSkipError (policy) or a plain error
// (failure), never a smaller local set.
func TestReadStaleLocal(t *testing.T) {
	defaults := []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg", "fanart4.jpg"}
	locked := fanartRows(4)
	locked.rows[1].Locked = true
	userSet := fanartRows(4)
	userSet.rows[2].Source = artist.ImageSourceUser
	withGhosts := fanartRows(4) // rows with Exists=false record no file
	withGhosts.rows = append(withGhosts.rows, artist.ArtistImage{ImageType: "fanart", SlotIndex: 4}, artist.ArtistImage{ImageType: "fanart", SlotIndex: 5})
	cases := []struct {
		name      string
		files     []string // written to the artist folder, each with distinct bytes
		total     int      // platform backdrops
		rows      artistImageReader
		profile   activeProfileProvider
		path      string // overrides the folder; "-" means none
		chmodName string
		cached    bool // no artist path; the files live in the image cache
		wantSlots int
		wantAny   int
		noTail    bool
		wantSkip  string
		wantErr   bool
	}{
		{name: "local set and tail", files: defaults, total: 5, rows: fanartRows(4), wantSlots: 4, wantAny: 4},
		{name: "nothing beyond the local count", files: defaults, total: 4, rows: fanartRows(4), noTail: true},
		{name: "rows with Exists=false are not files", files: defaults, total: 5, rows: withGhosts, wantSlots: 4, wantAny: 4},
		// The library uses backdrop*.jpg; only a lone fanart.jpg is under the
		// default convention, so the push-order slots are 1 but all 6 files are local.
		{name: "another known naming is still local", files: []string{"backdrop.jpg", "backdrop2.jpg", "backdrop3.jpg", "backdrop4.jpg", "backdrop5.jpg", "fanart.jpg"},
			total: 7, rows: fanartRows(1), wantSlots: 1, wantAny: 6},
		{name: "no path: fanart in the image cache is read", files: []string{"backdrop.jpg", "backdrop2.jpg", "backdrop3.jpg", "backdrop4.jpg", "backdrop5.jpg", "fanart.jpg"},
			total: 7, rows: fanartRows(1), cached: true, wantSlots: 1, wantAny: 6},
		{name: "profile naming sets the slot order", files: []string{"backdrop.jpg", "backdrop2.jpg", "backdrop3.jpg"}, total: 4, rows: fanartRows(3),
			profile: profileFn{p: &platform.Profile{ImageNaming: platform.ImageNaming{Fanart: []string{"backdrop.jpg"}}}}, wantSlots: 3, wantAny: 3},
		{name: "profile read error", files: defaults, total: 5, rows: fanartRows(4), profile: profileFn{err: errors.New("db locked")}, wantErr: true},
		{name: "no folder", files: defaults, total: 5, rows: fanartRows(4), path: "-", wantSkip: PruneSkipNoLocalFolder},
		{name: "empty folder", total: 5, rows: fanartRows(0), wantSkip: PruneSkipEmptyLocalFolder},
		{name: "folder listing error", files: defaults, total: 5, rows: fanartRows(4), path: "missing", wantErr: true},
		{name: "locked fanart", files: defaults, total: 5, rows: locked, wantSkip: PruneSkipProtectedFanart},
		{name: "user-set fanart", files: defaults, total: 5, rows: userSet, wantSkip: PruneSkipProtectedFanart},
		{name: "protection read error", files: defaults, total: 5, rows: &fakeArtistImages{rows: fanartRows(4).rows, err: errors.New("db locked")}, wantErr: true},
		{name: "image reader not wired", files: defaults, total: 5, wantErr: true},
		{name: "fewer files visible than recorded", files: defaults, total: 5, rows: fanartRows(5), wantSkip: PruneSkipPartialMount},
		{name: "unreadable local file", files: defaults, total: 5, rows: fanartRows(4), chmodName: "fanart3.jpg", wantSkip: PruneSkipUnreadableLocal},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.cached { // the cache holds one folder per artist ID
				dir = filepath.Join(dir, "a1")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for j, f := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte{byte(i), byte(j), 1}, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.chmodName != "" {
				f := filepath.Join(dir, tc.chmodName)
				if err := os.Chmod(f, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(f, 0o600) })
				if _, err := os.ReadFile(f); err == nil {
					t.Fatal("precondition: the file is still readable (running as root?)")
				}
			}
			p := New(Deps{Logger: silentLogger()})
			p.artistImages, p.platformService = tc.rows, tc.profile
			a := &artist.Artist{ID: "a1", Path: dir}
			if tc.cached {
				p.SetImageCacheDir(filepath.Dir(dir))
				a.Path = ""
			}
			switch tc.path {
			case "-":
				a.Path = ""
			case "":
			default:
				a.Path = filepath.Join(dir, tc.path)
			}
			slots, anyLocal, noTail, err := p.readStaleLocal(context.Background(), a, tc.total)
			var skip *pruneSkipError
			isSkip := errors.As(err, &skip)
			switch {
			case tc.wantSkip != "":
				if !isSkip || skip.reason != tc.wantSkip {
					t.Errorf("err = %v, want a %q skip", err, tc.wantSkip)
				}
			case tc.wantErr:
				if err == nil || isSkip {
					t.Errorf("err = %v, want a failure (not a skip)", err)
				}
			default:
				if err != nil || noTail != tc.noTail || len(slots) != tc.wantSlots || len(anyLocal) != tc.wantAny {
					t.Errorf("slots %d any %d noTail %v err %v, want %d %d %v", len(slots), len(anyLocal), noTail, err, tc.wantSlots, tc.wantAny, tc.noTail)
				}
				for _, sl := range slots {
					if !sl.ok {
						t.Error("a returned slot is unreadable: the read must decline instead")
					}
				}
			}
		})
	}
}
