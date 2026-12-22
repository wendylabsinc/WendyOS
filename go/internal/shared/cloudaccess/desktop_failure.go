package cloudaccess

func (e RenewUnavailableError) NeedsFreshCertificate() bool { return e.NeedsFreshCert }

func (OIDCSignInRefusedError) SignInRefused() {}
