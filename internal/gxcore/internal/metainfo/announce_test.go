package metainfo

import (
	"reflect"
	"testing"
)

func TestAnnounceIsUsedWhenTheListHasNoTracker(t *testing.T) {
	announce := []byte("25:http://t.example/announce")
	only := [][]string{{"http://t.example/announce"}}
	for list, want := range map[string][][]string{
		"":                                 only,
		"le":                               only,
		"llee":                             only,
		"ll0:ee":                           only,
		"i1e":                              only,
		"ll25:http://u.example/announceee": {{"http://u.example/announce"}},
	} {
		if got := supportedTrackers(announce, []byte(list)); !reflect.DeepEqual(got, want) {
			t.Errorf("announce-list %q = %v, want %v", list, got, want)
		}
	}
}
