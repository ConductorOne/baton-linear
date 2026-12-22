package connector

import (
	"context"
	"fmt"
	"strings"

	"github.com/conductorone/baton-linear/pkg/linear"
	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/connectorbuilder"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	"github.com/conductorone/baton-sdk/pkg/types/grant"
	sdkResource "github.com/conductorone/baton-sdk/pkg/types/resource"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var (
	_ connectorbuilder.ResourceSyncer         = (*userResourceType)(nil)
	_ connectorbuilder.AccountManagerLimited  = (*userResourceType)(nil)
	_ connectorbuilder.ResourceDeleterLimited = (*userResourceType)(nil)
)

const userRoleProfileKey = "user_role"

type userResourceType struct {
	resourceType *v2.ResourceType
	client       *linear.Client
}

func (o *userResourceType) ResourceType(_ context.Context) *v2.ResourceType {
	return o.resourceType
}

// Create a new connector resource for a Linear user.
func userResource(ctx context.Context, user *linear.User, parentResourceID *v2.ResourceId) (*v2.Resource, error) {
	names := strings.SplitN(user.Name, " ", 2)
	var firstName, lastName string
	switch len(names) {
	case 1:
		firstName = names[0]
	case 2:
		firstName = names[0]
		lastName = names[1]
	}

	var userRole string
	switch {
	case user.Owner:
		userRole = roleOwner
	case user.Admin:
		userRole = roleAdmin
	case user.Guest:
		userRole = roleGuest
	default:
		userRole = roleUser
	}

	profile := map[string]interface{}{
		"first_name":       firstName,
		"last_name":        lastName,
		"login":            user.Email,
		"user_id":          user.ID,
		userRoleProfileKey: userRole,
	}

	userTraitOptions := []sdkResource.UserTraitOption{
		sdkResource.WithEmail(user.Email, true),
	}
	if user.App {
		userTraitOptions = append(userTraitOptions, sdkResource.WithAccountType(v2.UserTrait_ACCOUNT_TYPE_SERVICE))
	}
	status := v2.Status_RESOURCE_STATUS_DISABLED
	if user.Active {
		status = v2.Status_RESOURCE_STATUS_ENABLED
	}

	ret, err := sdkResource.NewUserResource(
		user.Name,
		resourceTypeUser,
		user.ID,
		userTraitOptions,
		sdkResource.WithResourceProfile(profile),
		sdkResource.WithResourceStatus(status, ""),
		sdkResource.WithParentResourceID(parentResourceID),
		sdkResource.WithExternalID(&v2.ExternalId{Id: user.ID}),
	)
	if err != nil {
		return nil, err
	}

	return ret, nil
}

func (o *userResourceType) List(ctx context.Context, parentId *v2.ResourceId, token *pagination.Token) ([]*v2.Resource, string, annotations.Annotations, error) {
	var annotations annotations.Annotations
	if parentId == nil {
		return nil, "", nil, nil
	}

	bag, err := parsePageToken(token.Token, &v2.ResourceId{ResourceType: resourceTypeUser.Id})
	if err != nil {
		return nil, "", nil, err
	}

	users, nextToken, rlData, err := o.client.GetUsers(ctx, linear.GetResourcesVars{First: resourcePageSize, After: bag.PageToken()})
	annotations.WithRateLimiting(rlData)
	if err != nil {
		return nil, "", annotations, fmt.Errorf("linear-connector: failed to list users: %w", err)
	}

	pageToken, err := bag.NextToken(nextToken)
	if err != nil {
		return nil, "", annotations, err
	}

	var rv []*v2.Resource
	for _, user := range users {
		userCopy := user
		ur, err := userResource(ctx, &userCopy, parentId)
		if err != nil {
			return nil, "", annotations, err
		}
		rv = append(rv, ur)
	}

	return rv, pageToken, annotations, nil
}

func (o *userResourceType) Entitlements(_ context.Context, _ *v2.Resource, _ *pagination.Token) ([]*v2.Entitlement, string, annotations.Annotations, error) {
	return nil, "", nil, nil
}

func (o *userResourceType) Grants(ctx context.Context, resource *v2.Resource, pt *pagination.Token) ([]*v2.Grant, string, annotations.Annotations, error) {
	var rv []*v2.Grant
	userProfile := sdkResource.GetProfile(resource)
	userRole, present := sdkResource.GetProfileStringValue(userProfile, userRoleProfileKey)
	if !present {
		return nil, "", nil, fmt.Errorf("list-grants: user role was not present on profile")
	}
	rr, err := roleResource(ctx, userRole, resource.ParentResourceId)
	if err != nil {
		return nil, "", nil, err
	}
	gr := grant.NewGrant(rr, membership, resource.Id)

	rv = append(rv, gr)
	return rv, "", nil, nil
}

func (o *userResourceType) CreateAccountCapabilityDetails(_ context.Context) (*v2.CredentialDetailsAccountProvisioning, annotations.Annotations, error) {
	return &v2.CredentialDetailsAccountProvisioning{
		SupportedCredentialOptions: []v2.CapabilityDetailCredentialOption{
			v2.CapabilityDetailCredentialOption_CAPABILITY_DETAIL_CREDENTIAL_OPTION_NO_PASSWORD,
		},
		PreferredCredentialOption: v2.CapabilityDetailCredentialOption_CAPABILITY_DETAIL_CREDENTIAL_OPTION_NO_PASSWORD,
	}, nil, nil
}

// CreateAccount provisions a new Linear user by sending a workspace invite. The
// user only becomes a Linear User after they accept the invite, so this returns
// an ActionRequiredResult — there is no resource yet.
//
// Linear rejects invites for existing members and duplicate invites, so a user
// who already exists is returned as AlreadyExists and a pending invite is
// reported as still awaiting acceptance. This keeps retries idempotent.
func (o *userResourceType) CreateAccount(
	ctx context.Context,
	accountInfo *v2.AccountInfo,
	_ *v2.LocalCredentialOptions,
) (connectorbuilder.CreateAccountResponse, []*v2.PlaintextData, annotations.Annotations, error) {
	email := accountEmail(accountInfo)
	if email == "" {
		return nil, nil, nil, fmt.Errorf("baton-linear: email is required to create an invite")
	}

	existing, err := o.client.GetUserByEmail(ctx, email)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("baton-linear: failed to look up user by email: %w", err)
	}
	if existing != nil {
		if !existing.Active {
			return nil, nil, nil, status.Errorf(codes.FailedPrecondition, "baton-linear: %s already has a suspended Linear account, which must be reactivated rather than invited", email)
		}
		ur, err := userResource(ctx, existing, &v2.ResourceId{ResourceType: resourceTypeOrg.Id, Resource: existing.Organization.ID})
		if err != nil {
			return nil, nil, nil, err
		}
		return &v2.CreateAccountResponse_AlreadyExistsResult{
			Resource:              ur,
			IsCreateAccountResult: true,
		}, nil, nil, nil
	}

	pending, err := o.client.GetPendingOrganizationInvite(ctx, email)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("baton-linear: failed to look up pending invites: %w", err)
	}
	if pending != nil {
		return &v2.CreateAccountResponse_ActionRequiredResult{
			Resource:              nil,
			Message:               fmt.Sprintf("Invitation already pending for %s (invite ID: %s). The user must accept the invite to join the workspace.", email, pending.ID),
			IsCreateAccountResult: true,
		}, nil, nil, nil
	}

	role := accountRole(accountInfo)

	inviteID, err := o.client.CreateOrganizationInvite(ctx, email, role, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("baton-linear: failed to create organization invite: %w", err)
	}

	return &v2.CreateAccountResponse_ActionRequiredResult{
		Resource:              nil,
		Message:               fmt.Sprintf("Invitation sent to %s (invite ID: %s). The user must accept the invite to join the workspace.", email, inviteID),
		IsCreateAccountResult: true,
	}, nil, nil, nil
}

// Delete deprovisions a Linear user by suspending them. Linear does not delete
// user records; userSuspend revokes workspace access and invalidates sessions.
func (o *userResourceType) Delete(ctx context.Context, resourceId *v2.ResourceId) (annotations.Annotations, error) {
	if resourceId.GetResourceType() != resourceTypeUser.Id {
		return nil, fmt.Errorf("baton-linear: non-user resource passed to user delete: %s", resourceId.GetResourceType())
	}

	success, err := o.client.SuspendUser(ctx, resourceId.GetResource())
	if err != nil {
		return nil, fmt.Errorf("baton-linear: failed to suspend user: %w", err)
	}
	if !success {
		return nil, fmt.Errorf("baton-linear: userSuspend returned success=false")
	}
	return nil, nil
}

// accountEmail extracts the invitee's email from AccountInfo, preferring the
// primary email, then any email, then Login.
func accountEmail(accountInfo *v2.AccountInfo) string {
	if accountInfo == nil {
		return ""
	}
	for _, e := range accountInfo.GetEmails() {
		if e.GetIsPrimary() && e.GetAddress() != "" {
			return e.GetAddress()
		}
	}
	for _, e := range accountInfo.GetEmails() {
		if e.GetAddress() != "" {
			return e.GetAddress()
		}
	}
	return accountInfo.GetLogin()
}

// accountRole extracts the requested Linear role from the profile. Defaults to
// "user". Valid Linear values are admin, guest, user (owner is granted manually).
func accountRole(accountInfo *v2.AccountInfo) string {
	if accountInfo == nil {
		return ""
	}
	profile := accountInfo.GetProfile()
	if profile == nil {
		return ""
	}
	field, ok := profile.GetFields()[userRoleProfileKey]
	if !ok || field == nil {
		return ""
	}
	v := strings.ToLower(strings.TrimSpace(field.GetStringValue()))
	switch v {
	case roleAdmin, roleGuest, roleUser:
		return v
	default:
		return ""
	}
}

// userBuilder returns the user syncer. Users have no entitlements of their
// own, so the user resource type always skips the entitlements pass. The only
// grants users emit are role memberships, so when skipRoleGrants is true (the
// role resource type is excluded from the sync) the grants pass is skipped
// too — the role resources those grants target wouldn't exist in the sync.
func userBuilder(client *linear.Client, skipRoleGrants bool) *userResourceType {
	resourceType := proto.Clone(resourceTypeUser).(*v2.ResourceType)
	userAnnos := annotations.Annotations(resourceType.GetAnnotations())
	if skipRoleGrants {
		userAnnos.Update(&v2.SkipEntitlementsAndGrants{})
	} else {
		userAnnos.Update(&v2.SkipEntitlements{})
	}
	resourceType.Annotations = userAnnos
	return &userResourceType{
		resourceType: resourceType,
		client:       client,
	}
}
