/**
 * Copyright (c) HashiCorp, Inc.
 * Modifications Copyright (c) 2026 Norca contributors
 * SPDX-License-Identifier: MPL-2.0
 */

import Controller from '@ember/controller';
import { action } from '@ember/object';
import { inject as service } from '@ember/service';
import { isTesting } from '@ember/debug';

// The issuer the mock identity provider names in its responses.
export const MOCK_ISSUER = 'https://oidc-mock.example.com';

export default class OidcMockController extends Controller {
  @service router;

  queryParams = ['auth_method', 'client_nonce', 'redirect_uri', 'meta'];

  @action
  signIn(fakeAccount) {
    const url = `${this.redirect_uri.split('?')[0]}?code=${
      fakeAccount.accessor
    }&state=success&iss=${encodeURIComponent(MOCK_ISSUER)}`;
    if (isTesting()) {
      this.router.transitionTo(url);
    } else {
      window.location = url;
    }
  }

  @action
  failToSignIn() {
    const url = `${this.redirect_uri.split('?')[0]}?state=failure`;
    if (isTesting()) {
      this.router.transitionTo(url);
    } else {
      window.location = url;
    }
  }
}
