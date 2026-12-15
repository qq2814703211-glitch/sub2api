//go:build integration

package repository

import (
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"time"
)

func (s *RedeemCodeRepoSuite) TestListWithFilters_DefaultOrderUsedAtDescNullsLast() {
	user := s.createUser(uniqueTestValue(s.T(), "redeem-order") + "@example.com")
	now := time.Now().UTC().Truncate(time.Second)

	// Old (small id) code redeemed today must come before newer unused codes
	// whose used_at IS NULL — the production symptom was 782 newer unused ids
	// hiding the code that was actually redeemed.
	oldRedeemed, err := s.client.RedeemCode.Create().
		SetCode("ORDER-OLD-REDEEMED").SetType(service.RedeemTypeBalance).
		SetStatus(service.StatusUsed).SetUsedBy(user.ID).SetUsedAt(now).
		Save(s.ctx)
	s.Require().NoError(err)
	s.Require().NoError(s.repo.Create(s.ctx, &service.RedeemCode{Code: "ORDER-NEW-UNUSED-A", Type: service.RedeemTypeBalance, Value: 0, Status: service.StatusUnused}))
	s.Require().NoError(s.repo.Create(s.ctx, &service.RedeemCode{Code: "ORDER-NEW-UNUSED-B", Type: service.RedeemTypeBalance, Value: 0, Status: service.StatusUnused}))

	codes, _, err := s.repo.ListWithFilters(s.ctx, pagination.PaginationParams{Page: 1, PageSize: 10}, "", "", "")
	s.Require().NoError(err)
	s.Require().Len(codes, 3)
	s.Require().Equal("ORDER-OLD-REDEEMED", codes[0].Code)
	s.Require().Equal(oldRedeemed.ID, codes[0].ID)
	// NULL used_at rows stay last, tie-broken by id DESC.
	s.Require().Equal("ORDER-NEW-UNUSED-B", codes[1].Code)
	s.Require().Equal("ORDER-NEW-UNUSED-A", codes[2].Code)
}

func (s *RedeemCodeRepoSuite) TestListWithFilters_ExplicitUsedAtDescNullsLast() {
	user := s.createUser(uniqueTestValue(s.T(), "redeem-order-explicit") + "@example.com")
	now := time.Now().UTC().Truncate(time.Second)
	earlier := now.Add(-time.Hour)

	// Two redeemed codes with distinct used_at plus an unused code with a
	// smaller id: used_at DESC NULLS LAST must keep the unused row last even
	// when the caller sends sort_by=used_at&sort_order=desc explicitly.
	recent, err := s.client.RedeemCode.Create().
		SetCode("ORDER-EXPLICIT-RECENT").SetType(service.RedeemTypeBalance).
		SetStatus(service.StatusUsed).SetUsedBy(user.ID).SetUsedAt(now).Save(s.ctx)
	s.Require().NoError(err)
	older, err := s.client.RedeemCode.Create().
		SetCode("ORDER-EXPLICIT-OLDER").SetType(service.RedeemTypeBalance).
		SetStatus(service.StatusUsed).SetUsedBy(user.ID).SetUsedAt(earlier).Save(s.ctx)
	s.Require().NoError(err)
	s.Require().NoError(s.repo.Create(s.ctx, &service.RedeemCode{Code: "ORDER-EXPLICIT-UNUSED", Type: service.RedeemTypeBalance, Value: 0, Status: service.StatusUnused}))
	// Another unused row with a larger id than the redeemed ones to prove NULLS LAST
	// is not just an id ordering side effect.
	s.Require().NoError(s.repo.Create(s.ctx, &service.RedeemCode{Code: "ORDER-EXPLICIT-UNUSED-NEWER", Type: service.RedeemTypeBalance, Value: 0, Status: service.StatusUnused}))

	codes, _, err := s.repo.ListWithFilters(s.ctx, pagination.PaginationParams{
		Page: 1, PageSize: 10, SortBy: "used_at", SortOrder: "desc",
	}, "", "", "")
	s.Require().NoError(err)
	s.Require().Len(codes, 4)
	s.Require().Equal(recent.ID, codes[0].ID)
	s.Require().Equal(older.ID, codes[1].ID)
	s.Require().Equal("ORDER-EXPLICIT-UNUSED-NEWER", codes[2].Code)
	s.Require().Equal("ORDER-EXPLICIT-UNUSED", codes[3].Code)

	// Ascending keeps NULLS LAST too (same direction as PostgreSQL default,
	// stated explicitly so the contract does not drift).
	asc, _, err := s.repo.ListWithFilters(s.ctx, pagination.PaginationParams{
		Page: 1, PageSize: 10, SortBy: "used_at", SortOrder: "asc",
	}, "", "", "")
	s.Require().NoError(err)
	s.Require().Len(asc, 4)
	s.Require().Equal(older.ID, asc[0].ID)
	s.Require().Equal(recent.ID, asc[1].ID)
	s.Require().True(asc[2].UsedAt == nil)
	s.Require().True(asc[3].UsedAt == nil)
}

func (s *RedeemCodeRepoSuite) TestListWithFilters_DefaultOrderPaginatesAcrossPages() {
	user := s.createUser(uniqueTestValue(s.T(), "redeem-order-page") + "@example.com")
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Duration(45) * time.Minute)
	var expected []int64
	for i := 0; i < 25; i++ {
		code, err := s.client.RedeemCode.Create().
			SetCode(fmt.Sprintf("ORDER-PAGE-%02d", i)).
			SetType(service.RedeemTypeBalance).SetStatus(service.StatusUsed).
			SetUsedBy(user.ID).SetUsedAt(base.Add(time.Duration(i) * time.Minute)).
			Save(s.ctx)
		s.Require().NoError(err)
		expected = append(expected, code.ID)
	}
	// Newer unused codes must not occupy the first page.
	for i := 0; i < 5; i++ {
		s.Require().NoError(s.repo.Create(s.ctx, &service.RedeemCode{
			Code: fmt.Sprintf("ORDER-PAGE-UNUSED-%02d", i), Type: service.RedeemTypeBalance, Value: 0, Status: service.StatusUnused,
		}))
	}
	// Reverse expected: used_at DESC, id DESC.
	for i, j := 0, len(expected)-1; i < j; i, j = i+1, j-1 {
		expected[i], expected[j] = expected[j], expected[i]
	}

	var got []int64
	for page := 1; page <= 3; page++ {
		codes, result, err := s.repo.ListWithFilters(s.ctx, pagination.PaginationParams{Page: page, PageSize: 10}, "", "", "")
		s.Require().NoError(err)
		s.Require().Equal(int64(30), result.Total)
		for _, code := range codes {
			got = append(got, code.ID)
		}
	}
	s.Require().Len(got, 30)
	s.Require().Equal(expected, got[:25])
	for _, codeID := range got[25:] {
		code, err := s.repo.GetByID(s.ctx, codeID)
		s.Require().NoError(err)
		s.Require().Equal(service.StatusUnused, code.Status)
	}
}

func (s *RedeemCodeRepoSuite) TestListWithFilters_SortByValueAsc() {
	s.Require().NoError(s.repo.Create(s.ctx, &service.RedeemCode{Code: "VALUE-20", Type: service.RedeemTypeBalance, Value: 20, Status: service.StatusUnused}))
	s.Require().NoError(s.repo.Create(s.ctx, &service.RedeemCode{Code: "VALUE-10", Type: service.RedeemTypeBalance, Value: 10, Status: service.StatusUnused}))

	codes, _, err := s.repo.ListWithFilters(s.ctx, pagination.PaginationParams{
		Page:      1,
		PageSize:  10,
		SortBy:    "value",
		SortOrder: "asc",
	}, "", "", "")
	s.Require().NoError(err)
	s.Require().Len(codes, 2)
	s.Require().Equal("VALUE-10", codes[0].Code)
	s.Require().Equal("VALUE-20", codes[1].Code)
}

func (s *RedeemCodeRepoSuite) TestHistoryPaginationIsolationAndOrdering() {
	user := s.createUser("history@example.com")
	other := s.createUser("other-history@example.com")
	now := time.Now().UTC().Truncate(time.Second)
	var ids []int64
	types := []string{service.RedeemTypeBalance, service.RedeemTypeConcurrency, service.RedeemTypeSubscription, "admin_balance", "admin_concurrency"}
	for i := 0; i < 105; i++ {
		usedAt := now
		if i == 0 {
			usedAt = now.Add(time.Hour)
		}
		code, err := s.client.RedeemCode.Create().SetCode(fmt.Sprintf("HISTORY-%d", i)).SetType(types[i%len(types)]).SetStatus(service.StatusUsed).SetUsedBy(user.ID).SetUsedAt(usedAt).Save(s.ctx)
		s.Require().NoError(err)
		ids = append(ids, code.ID)
	}
	_, err := s.client.RedeemCode.Create().SetCode("OTHER-HISTORY").SetType(service.RedeemTypeSubscription).SetStatus(service.StatusUsed).SetUsedBy(other.ID).SetUsedAt(now.Add(2 * time.Hour)).Save(s.ctx)
	s.Require().NoError(err)
	expected := []int64{ids[0]}
	for i := len(ids) - 1; i > 0; i-- {
		expected = append(expected, ids[i])
	}
	for _, size := range []int{20, 50, 100} {
		var got []int64
		for page := 1; page <= (105+size-1)/size+1; page++ {
			codes, result, err := s.repo.ListByUserPaginated(s.ctx, user.ID, pagination.PaginationParams{Page: page, PageSize: size}, "")
			s.Require().NoError(err)
			s.Equal(int64(105), result.Total)
			s.LessOrEqual(len(codes), size)
			for _, code := range codes {
				s.Equal(user.ID, *code.UsedBy)
				got = append(got, code.ID)
			}
		}
		s.Equal(expected, got)
	}
	codes, result, err := s.repo.ListByUserPaginated(s.ctx, other.ID, pagination.PaginationParams{Page: 1, PageSize: 20}, "")
	s.Require().NoError(err)
	s.Equal(int64(1), result.Total)
	s.Require().Len(codes, 1)
	s.Equal("OTHER-HISTORY", codes[0].Code)
	empty := s.createUser("empty-history@example.com")
	codes, result, err = s.repo.ListByUserPaginated(s.ctx, empty.ID, pagination.PaginationParams{Page: 1, PageSize: 20}, "")
	s.Require().NoError(err)
	s.Empty(codes)
	s.Zero(result.Total)
}
