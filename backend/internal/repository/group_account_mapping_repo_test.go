package repository

import (
	"context"
	"errors"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// ModelPlazaService 通过类型断言发现这条可选能力；仓储方法若被删掉或改名，
// 广场的第四层来源会静默失效（正是本卡要修的症状），所以在这里钉死编译期断言。
var _ interface {
	ListAccountMappingModelsByGroup(ctx context.Context, groupID int64) ([]string, error)
} = (*groupRepository)(nil)

const accountMappingModelsQueryPattern = `SELECT DISTINCT jsonb_object_keys\(a\.credentials::jsonb -> 'model_mapping'\)\s+FROM accounts a\s+JOIN account_groups ag ON ag\.account_id = a\.id\s+WHERE ag\.group_id = \$1\s+AND a\.status = \$2\s+AND a\.deleted_at IS NULL\s+AND a\.credentials \? 'model_mapping'\s+AND jsonb_typeof\(a\.credentials::jsonb -> 'model_mapping'\) = 'object'\s+ORDER BY 1`

func TestListAccountMappingModelsByGroupScansKeys(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	mock.ExpectQuery(accountMappingModelsQueryPattern).
		WithArgs(int64(145), "active").
		WillReturnRows(sqlmock.NewRows([]string{"jsonb_object_keys"}).
			AddRow("qwen3.8-flash").
			AddRow("qwen4-max"))

	repo := newGroupRepositoryWithSQL(nil, db)
	got, err := repo.ListAccountMappingModelsByGroup(context.Background(), 145)
	require.NoError(t, err)
	require.Equal(t, []string{"qwen3.8-flash", "qwen4-max"}, got)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestListAccountMappingModelsByGroupEmptyIsNil(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	mock.ExpectQuery(accountMappingModelsQueryPattern).
		WithArgs(int64(145), "active").
		WillReturnRows(sqlmock.NewRows([]string{"jsonb_object_keys"}))

	repo := newGroupRepositoryWithSQL(nil, db)
	got, err := repo.ListAccountMappingModelsByGroup(context.Background(), 145)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestListAccountMappingModelsByGroupWithoutExecutorReturnsEmpty(t *testing.T) {
	var nilRepo *groupRepository
	got, err := nilRepo.ListAccountMappingModelsByGroup(context.Background(), 145)
	require.NoError(t, err)
	require.Empty(t, got)

	got, err = (&groupRepository{}).ListAccountMappingModelsByGroup(context.Background(), 145)
	require.NoError(t, err)
	require.Empty(t, got, "没有 SQL executor 时返回空而不是 panic")
}

func TestListAccountMappingModelsByGroupPropagatesErrors(t *testing.T) {
	t.Run("query error", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		mock.ExpectQuery(accountMappingModelsQueryPattern).
			WithArgs(int64(145), "active").
			WillReturnError(errors.New("boom"))

		repo := newGroupRepositoryWithSQL(nil, db)
		_, err = repo.ListAccountMappingModelsByGroup(context.Background(), 145)
		require.EqualError(t, err, "boom")
	})

	t.Run("scan error", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		mock.ExpectQuery(accountMappingModelsQueryPattern).
			WithArgs(int64(145), "active").
			WillReturnRows(sqlmock.NewRows([]string{"jsonb_object_keys"}).AddRow(nil))

		repo := newGroupRepositoryWithSQL(nil, db)
		_, err = repo.ListAccountMappingModelsByGroup(context.Background(), 145)
		require.Error(t, err)
	})

	t.Run("row iteration error", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		mock.ExpectQuery(accountMappingModelsQueryPattern).
			WithArgs(int64(145), "active").
			WillReturnRows(sqlmock.NewRows([]string{"jsonb_object_keys"}).
				AddRow("qwen4-max").
				RowError(0, errors.New("broken cursor")))

		repo := newGroupRepositoryWithSQL(nil, db)
		_, err = repo.ListAccountMappingModelsByGroup(context.Background(), 145)
		require.EqualError(t, err, "broken cursor")
	})
}
