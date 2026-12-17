import { BrowserRouter } from 'react-router-dom';
import { AuthorizerProvider } from '@authorizerdev/authorizer-react';
import Root from './Root';
import { createRandomString } from './utils/common';
import {
	currentRedirectContext,
	resolveRedirectURL,
	serverValidationURL,
} from './utils/redirect';

declare global {
	interface Window {
		__authorizer__: any;
	}
}

export default function App() {
	const queryParams = new URLSearchParams(window.location.search);
	const fragmentParams = new URLSearchParams(
		window.location.hash ? window.location.hash.substring(1) : ``,
	);
	const getParam = (key: string): string =>
		queryParams.get(key) || fragmentParams.get(key) || '';

	const state = getParam('state') || createRandomString();
	const scope = getParam('scope')
		? getParam('scope').toString().split(' ')
		: ['openid', 'profile', 'email'];

	const urlProps: Record<string, any> = {
		state,
		scope,
	};

	// Never hand the SDK a redirect URL the server has not validated (see
	// utils/redirect.ts). A safe one it has not seen yet is sent to it first.
	const redirectContext = currentRedirectContext();
	const validationURL = serverValidationURL(
		redirectContext,
		window.location.pathname,
	);
	if (validationURL) {
		window.location.replace(validationURL);
		return null;
	}
	urlProps.redirectURL = resolveRedirectURL(redirectContext);
	const globalState: Record<string, string> = {
		...window['__authorizer__'],
		...urlProps,
	};
	return (
		<div className="app-shell">
			<header className="app-brand">
				{globalState.organizationLogo && (
					<img
						src={globalState.organizationLogo}
						alt="logo"
						width={56}
						height={56}
					/>
				)}
				<h1>{globalState.organizationName}</h1>
			</header>
			<main className="container">
				<BrowserRouter>
					<AuthorizerProvider
						config={{
							authorizerURL: window.location.origin,
							redirectURL: globalState.redirectURL,
							clientID: globalState.clientId,
						}}
					>
						<Root globalState={globalState} />
					</AuthorizerProvider>
				</BrowserRouter>
			</main>
		</div>
	);
}
