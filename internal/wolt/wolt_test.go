package wolt

import (
	"strings"
	"testing"
	"time"
)

const fixturePage = `{
  "city": "belgrade",
  "city_data": {
    "name": "Belgrade",
    "slug": "belgrade",
    "country_code_alpha2": "RS",
    "country_code_alpha3": "SRB"
  },
  "expires_in_seconds": 60,
  "sections": [
    {
      "title": "Categories",
      "id": "categories",
      "items": [
        {
          "template": "square-title-bottom",
          "title": "Pizza",
          "link": {"target": "category-pizza:belgrade", "type": "category"}
        },
        {
          "template": "square-title-bottom",
          "title": "Sushi",
          "link": {"target": "category-sushi:belgrade", "type": "category"}
        }
      ]
    },
    {
      "title": "All restaurants",
      "id": "restaurants",
      "items": [
        {
          "template": "venue-large",
          "title": "Chickenero",
          "track_id": "venue-chickenero",
          "image": {"url": "https://imageproxy.wolt.com/img1.jpg"},
          "link": {"target": "624d737c33803b4ef68b3361", "type": "venue-id"},
          "sorting": {"sortables": [
            {"id": "rating", "value": 9},
            {"id": "delivery-price", "value": 199},
            {"id": "delivery-estimate", "value": 28},
            {"id": "preparation-estimate", "value": 4},
            {"id": "distance", "value": 1200}
          ]},
          "filtering": {"filters": [
            {"id": "primary", "values": ["sandwich", "street_food"]},
            {"id": "price-range", "values": ["price-range-2"]},
            {"id": "wolt-plus", "values": []}
          ]},
          "venue": {
            "address": "Grcica Milenka 41",
            "rating": {"score": 9, "rating": 250},
            "online_status": {"is_online": true, "human_string": "Online"},
            "brand_image": {"url": "https://imageproxy.wolt.com/brand1.jpg"},
            "badges": []
          }
        },
        {
          "template": "venue-medium",
          "title": "Roll Sushi",
          "track_id": "venue-roll-sushi",
          "image": {"url": "https://imageproxy.wolt.com/img2.jpg"},
          "link": {"target": "abc1230000000000000abc12", "type": "venue-id"},
          "sorting": {"sortables": [
            {"id": "rating", "value": 8},
            {"id": "delivery-estimate", "value": 35}
          ]},
          "filtering": {"filters": [
            {"id": "primary", "values": ["sushi", "japanese"]},
            {"id": "wolt-plus", "values": ["yes"]}
          ]},
          "venue": {
            "address": "Knez Mihailova 12",
            "online_status": {"is_online": false, "human_string": "Offline"}
          }
        },
        {
          "template": "venue-large",
          "title": "Šljiva Bar",
          "track_id": "venue-sljiva",
          "image": {"url": "https://imageproxy.wolt.com/img3.jpg"},
          "link": {"target": "deadbeef00000000deadbeef", "type": "venue-id"},
          "sorting": {"sortables": [
            {"id": "rating", "value": 9},
            {"id": "delivery-estimate", "value": 22}
          ]},
          "filtering": {"filters": [
            {"id": "primary", "values": ["serbian"]}
          ]},
          "venue": {
            "address": "Cara Dušana 5",
            "online_status": {"is_online": true, "human_string": "Online"}
          }
        }
      ]
    }
  ]
}`

func TestParseRestaurants(t *testing.T) {
	snap, err := ParseRestaurants([]byte(fixturePage), time.Now().UTC())
	if err != nil {
		t.Fatalf("ParseRestaurants: %v", err)
	}
	if snap.City != "belgrade" {
		t.Errorf("city: got %q want belgrade", snap.City)
	}
	if snap.CityName != "Belgrade" {
		t.Errorf("city name: got %q want Belgrade", snap.CityName)
	}
	if snap.Country != "RS" {
		t.Errorf("country: got %q want RS", snap.Country)
	}
	if len(snap.Venues) != 3 {
		t.Fatalf("expected 3 venues, got %d: %+v", len(snap.Venues), snap.Venues)
	}
	if len(snap.Categories) != 2 {
		t.Errorf("expected 2 categories, got %d: %+v", len(snap.Categories), snap.Categories)
	}

	byID := map[string]Venue{}
	for _, v := range snap.Venues {
		byID[v.ID] = v
	}
	chick := byID["624d737c33803b4ef68b3361"]
	if chick.Title != "Chickenero" {
		t.Errorf("chick title: got %q", chick.Title)
	}
	if chick.Slug != "chickenero" {
		t.Errorf("chick slug: got %q want chickenero", chick.Slug)
	}
	if chick.Rating != 9 || chick.DeliveryEstimateMin != 28 || chick.DeliveryPriceCents != 199 {
		t.Errorf("chick sortables wrong: rating=%v dt=%v dp=%v", chick.Rating, chick.DeliveryEstimateMin, chick.DeliveryPriceCents)
	}
	if !chick.Online {
		t.Errorf("chick should be online")
	}
	if chick.PriceRange != "price-range-2" {
		t.Errorf("chick price range: got %q", chick.PriceRange)
	}
	if len(chick.Categories) != 2 || chick.Categories[0] != "sandwich" {
		t.Errorf("chick categories: got %v", chick.Categories)
	}

	roll := byID["abc1230000000000000abc12"]
	if roll.Online {
		t.Errorf("roll should be offline")
	}
	hasWoltPlus := false
	for _, b := range roll.Badges {
		if b == "wolt-plus" {
			hasWoltPlus = true
		}
	}
	if !hasWoltPlus {
		t.Errorf("roll should have wolt-plus badge: %v", roll.Badges)
	}

	sljiva := byID["deadbeef00000000deadbeef"]
	if sljiva.Title != "Šljiva Bar" {
		t.Errorf("sljiva title: got %q", sljiva.Title)
	}
}

func TestParseRestaurantsRejectsEmpty(t *testing.T) {
	if _, err := ParseRestaurants([]byte(""), time.Now()); err == nil {
		t.Error("expected error on empty body")
	}
	if _, err := ParseRestaurants([]byte(`{"sections":[]}`), time.Now()); err == nil {
		t.Error("expected error when no venues found")
	}
}

func TestFoldSerbianAndExtended(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"Šljiva", "sljiva"},
		{"Pistaći", "pistaci"},
		{"Crna ČOKOLADA", "crna cokolada"},
		{"Đanduja", "djanduja"},
		{"café", "cafe"},
		{"jalapeño", "jalapeno"},
		{"Žuti", "zuti"},
		{"Ñoño", "nono"},
		{"plain ascii", "plain ascii"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := Fold(tc.in); got != tc.want {
			t.Errorf("Fold(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBaseURLPointsAtConsumerAPI(t *testing.T) {
	if !strings.HasPrefix(BaseURL, "https://consumer-api.wolt.com") {
		t.Errorf("BaseURL %q must point at consumer-api.wolt.com", BaseURL)
	}
}
