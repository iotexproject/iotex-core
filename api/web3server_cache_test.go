package api

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/cache/ttl"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/mock/gomock"

	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/server/itx/nodestats"
)

func TestWeb3MethodLabels(t *testing.T) {
	for _, method := range []string{"eth_accounts", "eth_newFilter", "eth_newBlockFilter", "debug_traceCall", "eth_sign", "eth_deleteBundle"} {
		require.Equal(t, method, web3MethodLabel(method))
	}
	for _, method := range []string{"", "other_method", "eth_accounts_extra", "requests_total"} {
		require.Equal(t, "unknown", web3MethodLabel(method))
	}

	handler := &web3Handler{coreService: &coreService{apiStats: nodestats.NewAPILocalStats()}}
	for i := 0; i < 3; i++ {
		writer := apitypes.NewResponseWriter(func(response interface{}) (int, error) {
			require.ErrorContains(t, response.(*web3Response).err, "web3 method not found")
			return 0, nil
		})
		request := fmt.Sprintf(`{"jsonrpc":"2.0","method":"label_test_%d","id":1}`, i)
		require.NoError(t, handler.HandlePOSTReq(context.Background(), strings.NewReader(request), writer))
	}
	writer := apitypes.NewResponseWriter(func(response interface{}) (int, error) {
		require.NoError(t, response.(*web3Response).err)
		return 0, nil
	})
	require.NoError(t, handler.HandlePOSTReq(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","method":"eth_accounts","id":1}`), writer))
	registry := prometheus.NewRegistry()
	registry.MustRegister(_web3ServerMtc, _web3ServerLatency)
	metrics, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, metrics, 2)
	for _, family := range metrics {
		foundUnknown, foundKnown := false, false
		for _, metric := range family.Metric {
			label := metric.Label[0].GetValue()
			require.False(t, strings.HasPrefix(label, "label_test_"))
			if label == "unknown" {
				foundUnknown = true
				if metric.Counter != nil {
					require.GreaterOrEqual(t, metric.Counter.GetValue(), float64(3))
				} else {
					require.GreaterOrEqual(t, metric.Summary.GetSampleCount(), uint64(3))
				}
			}
			if label == "eth_accounts" {
				foundKnown = true
			}
		}
		require.True(t, foundUnknown)
		require.True(t, foundKnown)
	}
}

func TestWeb3FilterCapacity(t *testing.T) {
	core := NewMockCoreService(gomock.NewController(t))
	var height uint64
	core.EXPECT().TipHeight().DoAndReturn(func() uint64 { height++; return height }).AnyTimes()
	backend, err := ttl.NewCache()
	require.NoError(t, err)
	cache := newFilterCache(&localCache{ttlCache: backend}, time.Minute)
	handler := &web3Handler{coreService: core, cache: cache}
	var first, second string
	for i := 0; i < maxFilterCacheSize; i++ {
		var id interface{}
		if i%2 == 0 {
			id, err = handler.newFilter(&filterObject{FromBlock: strconv.Itoa(i + 1), ToBlock: strconv.Itoa(i + 2)})
		} else {
			id, err = handler.newBlockFilter()
		}
		require.NoError(t, err)
		if i == 0 {
			first = strings.TrimPrefix(id.(string), "0x")
		} else if i == 1 {
			second = strings.TrimPrefix(id.(string), "0x")
		}
	}
	entry := cache.expires[first]
	entry.expires = time.Now().Add(30 * time.Second)
	cache.expires[first] = entry
	entry = cache.expires[second]
	entry.expires = time.Now().Add(31 * time.Second)
	cache.expires[second] = entry
	id, err := handler.newFilter(&filterObject{FromBlock: "10000", ToBlock: "10001"})
	require.NoError(t, err)
	require.Len(t, cache.expires, maxFilterCacheSize)
	require.NotContains(t, cache.expires, first)
	_, ok := cache.Get(first)
	require.False(t, ok)
	_, ok = cache.Get(strings.TrimPrefix(id.(string), "0x"))
	require.True(t, ok)
	id, err = handler.newBlockFilter()
	require.NoError(t, err)
	require.Len(t, cache.expires, maxFilterCacheSize)
	require.NotContains(t, cache.expires, second)
	_, ok = cache.Get(second)
	require.False(t, ok)
	_, ok = cache.Get(strings.TrimPrefix(id.(string), "0x"))
	require.True(t, ok)
	replacement, err := handler.newFilter(&filterObject{FromBlock: "1", ToBlock: "2"})
	require.NoError(t, err)
	require.Len(t, cache.expires, maxFilterCacheSize)
	// filter ids are random: the same filter installed again gets a new id,
	// and the evicted id stays gone
	request := gjson.Parse(fmt.Sprintf(`{"params":[%q]}`, "0x"+first))
	removed, err := handler.uninstallFilter(&request)
	require.NoError(t, err)
	require.Equal(t, false, removed)
	request = gjson.Parse(fmt.Sprintf(`{"params":[%q]}`, replacement))
	removed, err = handler.uninstallFilter(&request)
	require.NoError(t, err)
	require.Equal(t, true, removed)
	_, err = handler.newBlockFilter()
	require.NoError(t, err)
	require.Len(t, cache.expires, maxFilterCacheSize)

	var expiredKey string
	for key := range cache.expires {
		expiredKey = key
		entry := cache.expires[key]
		entry.expires = time.Now().Add(-time.Second)
		cache.expires[key] = entry
	}
	_, err = handler.newBlockFilter()
	require.NoError(t, err)
	require.Len(t, cache.expires, 1)
	_, ok = cache.Get(expiredKey)
	require.False(t, ok)
}

func TestFilterCacheConcurrentCapacity(t *testing.T) {
	backend, err := ttl.NewCache()
	require.NoError(t, err)
	cache := newFilterCache(&localCache{ttlCache: backend}, time.Minute)
	var wg sync.WaitGroup
	var installed atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < maxFilterCacheSize/4; j++ {
				err := cache.Set(fmt.Sprintf("%d_%d", i, j), []byte{1})
				if err == nil {
					installed.Add(1)
				}
				assert.NoError(t, err)
			}
		}(i)
	}
	wg.Wait()
	var retained int
	for i := 0; i < 8; i++ {
		for j := 0; j < maxFilterCacheSize/4; j++ {
			if _, ok := cache.Get(fmt.Sprintf("%d_%d", i, j)); ok {
				retained++
			}
		}
	}
	require.Equal(t, maxFilterCacheSize, retained)
	require.Equal(t, int64(2*maxFilterCacheSize), installed.Load())
	require.Len(t, cache.expires, maxFilterCacheSize)
}
