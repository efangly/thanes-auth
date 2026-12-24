package services

import (
	"context"
	"testing"

	"github.com/efangly/smtrack-authentication/internal/core/domain"
	"github.com/efangly/smtrack-authentication/internal/core/ports"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func userServiceWithDemo(repo *mockUserRepo, demo DemoAccess) ports.UserService {
	return NewUserService(repo, &mockTenantRepo{FindByIDFn: tenantsExist}, &mockDepartmentRepo{FindByIDsFn: departmentsExist},
		&mockRoleRepo{}, newMockCache(), newMockUpload(), &fakeHasher{}, newMockAuditService(), demo)
}

func TestUserService_Create_PublicRegistrationGoesToTheDemoTenant(t *testing.T) {
	tests := []struct {
		name    string
		demo    DemoAccess
		wantErr string
	}{
		{"placed in the demo tenant", DemoAccess{TenantID: "T1", DepartmentIDs: []string{"D1"}}, ""},
		{"off when not configured", DemoAccess{}, "registration is not available"},
		{"hidden demo tenant", DemoAccess{TenantID: "HIDDEN"}, "tenant not found"},
		{"missing demo tenant", DemoAccess{TenantID: "T9"}, "tenant not found"},
		{"department of another tenant", DemoAccess{TenantID: "T1", DepartmentIDs: []string{"D3"}}, "department not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := userServiceWithDemo(&mockUserRepo{CreateFn: echoUser}, tt.demo)

			user, err := svc.Create(context.Background(),
				&domain.User{Username: "u1", Password: testPassword, Role: domain.RoleGuest, TenantID: "T2"}, nil)

			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "T1", user.TenantID)
			assert.Equal(t, []string{"D1"}, user.DepartmentIDs)
			assert.Equal(t, domain.RoleGuest, user.Role)
		})
	}
}

func TestUserService_RemoveSelf(t *testing.T) {
	demo := DemoAccess{TenantID: "T1"}
	tests := []struct {
		name    string
		role    domain.Role
		tenant  string
		demo    DemoAccess
		allowed bool
	}{
		{"demo guest", domain.RoleGuest, "T1", demo, true},
		{"guest of a real tenant", domain.RoleGuest, "T2", demo, false},
		{"promoted user", domain.RoleUser, "T1", demo, false},
		{"registration off", domain.RoleGuest, "T1", DemoAccess{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleted := ""
			svc := userServiceWithDemo(&mockUserRepo{
				FindByIDFn: findUserIn(tt.role, tt.tenant),
				DeleteFn: func(_ context.Context, id, by string) (*domain.User, error) {
					assert.Equal(t, id, by)
					deleted = id
					return &domain.User{ID: id, Username: "user1"}, nil
				},
			}, tt.demo)

			err := svc.RemoveSelf(context.Background(), &domain.Actor{ID: "U1", Role: domain.RoleGuest, Tier: domain.TierGuest})

			if tt.allowed {
				require.NoError(t, err)
				assert.Equal(t, "U1", deleted)
			} else {
				assert.Error(t, err)
				assert.Empty(t, deleted)
			}
		})
	}
}
