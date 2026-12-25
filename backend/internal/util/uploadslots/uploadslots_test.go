package uploadslots

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func visitor(i int) netip.Prefix {
	return netip.MustParsePrefix(fmt.Sprintf("2001:db8:0:%x::/64", i))
}

func Test_Slots_AreBoundedPerAddressPerGroupAndInAll(t *testing.T) {
	s := New(Limits{Total: 8, PerGroup: 6, PerAddress: 4})
	var places []*Place
	take := func(group string, address netip.Prefix) string {
		place, refused := s.Take(group, address, nil)
		if refused == "" {
			places = append(places, place)
		}
		return refused
	}

	for range 4 {
		require.Empty(t, take("a", visitor(1)))
	}
	assert.Equal(t, "address_uploads", take("a", visitor(1)))
	require.Empty(t, take("a", visitor(2)))
	assert.Equal(t, "address_uploads", take("a", visitor(2)), "over half full: a quarter of an address's places")
	require.Empty(t, take("a", visitor(3)))
	assert.Equal(t, "uploads_full", take("a", visitor(4)), "one group's share")
	require.Empty(t, take("b", visitor(4)))
	require.Empty(t, take("b", visitor(5)))
	assert.Equal(t, "uploads_full", take("c", visitor(6)), "in all")

	for _, place := range places {
		place.Release()
		place.Release() // counted once
	}
	assert.Zero(t, s.InUse())
	assert.Empty(t, s.groups)
	assert.Empty(t, s.byAddress)
}

// Relayed visitors can't be told apart, so they come without an address.
func Test_Slots_WithoutAnAddress_OnlyTheGroupCounts(t *testing.T) {
	s := New(Limits{Total: 100, PerGroup: 40, PerAddress: 1})
	for range 40 {
		_, refused := s.Take("a", netip.Prefix{}, nil)
		require.Empty(t, refused)
	}
	_, refused := s.Take("a", netip.Prefix{}, nil)
	assert.Equal(t, "uploads_full", refused)
	assert.Empty(t, s.byAddress)
}

// 8 addresses with 16 slow bodies each would otherwise hold all 128 places.
func Test_Slots_AFewAddresses_CantFillAGroup(t *testing.T) {
	s := New(Limits{Total: 512, PerGroup: 128, PerAddress: 16})
	for i := range 8 * 16 {
		_, _ = s.Take("a", visitor(i/16), nil)
	}
	assert.Equal(t, 80, s.InUse())
	for i := range 48 {
		_, refused := s.Take("a", visitor(100+i), nil)
		require.Empty(t, refused, i)
	}
}

// Bodies that wait here must not keep out those still on their way, up to a limit.
func Test_Slots_ArrivedBodies_LeaveTheirPlaceToOthers(t *testing.T) {
	s := New(Limits{Total: 8, PerGroup: 2, PerGroupHeld: 5, PerAddress: 1})
	var places []*Place
	take := func(group string) string {
		place, refused := s.Take(group, visitor(len(places)), nil)
		if refused == "" {
			places = append(places, place)
		}
		return refused
	}
	for range 4 {
		require.Empty(t, take("a"))
		places[len(places)-1].Arrived()
		places[len(places)-1].Arrived()
	}
	require.Empty(t, take("a"))
	assert.Equal(t, "uploads_full", take("a"), "five held, though only one is being read")
	require.Empty(t, take("b"))
	require.Empty(t, take("b"))
	assert.Equal(t, "uploads_full", take("b"), "two being read")
	require.Empty(t, take("c"))
	assert.Equal(t, "uploads_full", take("d"), "in all")
	for _, place := range places {
		place.Release()
		place.Arrived()
	}
	assert.Zero(t, s.InUse())
	assert.Empty(t, s.groups)
	assert.Empty(t, s.byAddress)
}

func stalled() *Body {
	return NewBody(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", http.NoBody), 1)
}

func Test_Slots_AFullGroup_TakesTheOldestSlowPlaceForANewAddress(t *testing.T) {
	s := New(Limits{Total: 100, PerGroup: 4, PerAddress: 8})
	places := make([]*Place, 4)
	for i := range places {
		places[i], _ = s.Take("a", visitor(i/2), stalled())
		require.NotNil(t, places[i])
		places[i].since = places[i].since.Add(time.Duration(i-3) * 400 * time.Millisecond)
	}
	refusal := func(address netip.Prefix) string {
		_, refused := s.Take("a", address, stalled())
		return refused
	}
	// Ages: 1.2, 0.8, 0.4 and 0 seconds.
	assert.Equal(t, "uploads_full", refusal(visitor(1)), "who holds places can't take another's")
	assert.Empty(t, refusal(visitor(9)))
	assert.True(t, places[0].body.cut)
	assert.Equal(t, "uploads_full", refusal(visitor(8)), "the others haven't had their second")
	assert.Equal(t, 5, s.InUse(), "the one cut off still has its memory")
	assert.Equal(t, 4, s.groups["a"].held)
	places[0].Release()
	assert.Equal(t, 4, s.InUse())
	assert.Equal(t, 1, s.byAddress[visitor(0)])

	places[1].since = places[1].since.Add(-time.Second)
	require.True(t, places[1].body.end(true))
	assert.Equal(t, "uploads_full", refusal(visitor(8)), "a body that is here isn't cut off")
	assert.False(t, places[1].body.cut)
}

// A cut that comes as the body ends: either it is read in full or its place has gone.
func Test_Body_CutOffWhileReading_IsReadInFullOrNotAtAll(t *testing.T) {
	cuts := 0
	for range 2000 {
		text := strings.Repeat("x", startBytes+10)
		body := NewBody(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(text)), 64<<10)
		cut := make(chan bool)
		go func() { cut <- body.cutOff() }()
		read, err := body.Read()
		if <-cut {
			cuts++
			require.ErrorIs(t, err, ErrCut)
			require.Nil(t, read)
		} else {
			require.NoError(t, err)
			require.Len(t, read, len(text))
		}
	}
	t.Logf("%d of 2000 were cut off", cuts)
}

func Test_Slots_UnderLoad_AllPlacesAreGivenBack(t *testing.T) {
	s := New(Limits{Total: 40, PerGroup: 8, PerGroupHeld: 12, PerAddress: 4})
	var senders sync.WaitGroup
	for i := range 100 {
		senders.Go(func() {
			for n := range 200 {
				body := stalled()
				place, refused := s.Take(fmt.Sprint(i%3), visitor((i+n)%60), body)
				if refused != "" {
					continue
				}
				s.mu.Lock()
				place.since = place.since.Add(-time.Duration(n%2) * time.Hour)
				assert.LessOrEqual(t, s.total, 40)
				for _, g := range s.groups {
					assert.LessOrEqual(t, len(g.reading), 8)
					assert.LessOrEqual(t, g.held, 12)
				}
				s.mu.Unlock()
				if _, err := body.Read(); err == nil {
					place.Arrived()
				}
				place.Release()
			}
		})
	}
	senders.Wait()
	assert.Zero(t, s.InUse())
	assert.Empty(t, s.groups)
	assert.Empty(t, s.byAddress)
}

// readOver sends raw parts of a 5,000 byte body over a connection, wait apart, and
// returns the answer and how long it took.
func readOver(t *testing.T, wait time.Duration, parts ...int) (string, time.Duration) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		LimitUnread(w)
		body, err := NewBody(w, r, 1<<20).Read()
		_, _ = fmt.Fprintf(w, "read %d, failed %t", len(body), err != nil)
	}))
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	start := time.Now()
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: 5000\r\n\r\n")
	require.NoError(t, err)
	go func() {
		for i, part := range parts {
			if i > 0 {
				time.Sleep(wait)
			}
			_, _ = io.WriteString(conn, strings.Repeat("x", part))
		}
	}()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	answer, err := io.ReadAll(conn)
	require.NoError(t, err)
	return string(answer), time.Since(start)
}

func Test_ReadBody_TooSlow_IsCutOff(t *testing.T) {
	t.Cleanup(SetTimeoutsForTests(200*time.Millisecond, time.Second))

	answer, took := readOver(t, 0, 5000)
	assert.Contains(t, answer, "read 5000, failed false")
	assert.Less(t, took, 200*time.Millisecond)

	answer, took = readOver(t, 0, 1)
	assert.Contains(t, answer, "failed true", "nothing much at the start")
	assert.Less(t, took, 900*time.Millisecond)

	answer, _ = readOver(t, 500*time.Millisecond, 4000, 1000)
	assert.Contains(t, answer, "read 5000, failed false", "a slow end is fine")

	answer, took = readOver(t, 0, 4000)
	assert.Contains(t, answer, "failed true", "but not for ever")
	assert.GreaterOrEqual(t, took, time.Second)
}

func Test_ReadBody_SizesAroundTheLimits(t *testing.T) {
	read := func(size int, limit int64) (int, error) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", size)))
		body, err := NewBody(httptest.NewRecorder(), r, limit).Read()
		return len(body), err
	}
	for _, size := range []int{0, 1, startBytes - 1, startBytes, startBytes + 1, 64 << 10} {
		n, err := read(size, 64<<10)
		require.NoError(t, err, size)
		assert.Equal(t, size, n)
	}
	for _, limit := range []int64{10, 64 << 10} {
		_, err := read(int(limit)+1, limit)
		var tooLarge *http.MaxBytesError
		assert.ErrorAs(t, err, &tooLarge, limit)
	}
}
