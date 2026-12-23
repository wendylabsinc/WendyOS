package config

// LoginIdentity is the non-secret portion of a saved operator login that must
// survive certificate rotation before a connection can renew that login.
type LoginIdentity struct {
	Name, CloudDashboard, CloudGRPC, OAuthIssuer, ServiceAccount, Organization string
	Principal, UserID                                                          string
	// If no operator is known, only the identical certificate is safe.
	unscopedPEM string
}

// ConnectionCertificate copies the primary dial credential and captures its
// owner without copying any session secrets into the identity.
func (a AuthConfig) ConnectionCertificate() CertificateInfo {
	if len(a.Certificates) == 0 {
		return CertificateInfo{}
	}
	c := a.Certificates[0]
	principal := c.CertificatePrincipal()
	if principal == "" {
		principal = c.PrincipalURI
	}
	id := LoginIdentity{
		Name: a.Name, CloudDashboard: a.CloudDashboard, CloudGRPC: a.CloudGRPC,
		OAuthIssuer: a.OAuthIssuer, ServiceAccount: a.ServiceAccount, Organization: a.OrganizationKey(),
		Principal: principal, UserID: c.UserID,
	}
	if principal == "" && c.UserID == "" {
		id.unscopedPEM = c.PemCertificate
	}
	c.LoginIdentity = &id
	return c
}
