import {Authenticated, Refine} from "@refinedev/core";
import routerProvider, {CatchAllNavigate, NavigateToResource,} from "@refinedev/react-router";
import {BrowserRouter, Navigate, Outlet, Route, Routes} from "react-router";
import {accessControlProvider, oidcAuth, pbClient, pbAuthProvider, pbDataProvider, pbLiveProvider, turbineRestProvider,} from "@/providers/pocketbase";
import {Layout} from "@/components/layout";
import {WorkflowList} from "@/pages/workflows/list";
import {WorkflowSteps} from "@/pages/workflows/steps";
import {QueueList} from "@/pages/queues/list";
import {ScheduledList} from "@/pages/scheduled/list";
import {LoginPage} from "@/pages/login";
import {CallbackPage} from "@/pages/callback";
import {ForbiddenPage} from "@/pages/forbidden";
import {routerBasename} from "@/lib/config";
import {KVList} from "@/pages/kv/index";
import {SettingsLayout} from "@/pages/settings/index";
import {WebhookList} from "@/pages/webhooks/index";
import {NotificationList} from "@/pages/notifications/index";
import {ProductList} from "@/pages/products/index";

function PaddedOutlet() {
    return (
        <div className="flex-1 overflow-y-auto bg-card p-6">
            <Outlet/>
        </div>
    );
}

/** Unauthenticated: login, except a signed-in user without any role goes to the forbidden screen. */
function UnauthenticatedFallback() {
    if (oidcAuth && pbClient.authStore.token && oidcAuth.level() === "none") {
        return <Navigate to="/forbidden" replace/>;
    }
    return <CatchAllNavigate to="/login"/>;
}

function App() {
    return (
        <BrowserRouter basename={routerBasename()}>
            <Refine
                routerProvider={routerProvider}
                dataProvider={{default: pbDataProvider, turbine: turbineRestProvider}}
                authProvider={pbAuthProvider}
                accessControlProvider={accessControlProvider}
                liveProvider={pbLiveProvider}
                resources={[
                    {
                        name: "pt_workflow_status",
                        list: "/workflows",
                        meta: {label: "Workflows", dataProviderName: "turbine"},
                    },
                    {
                        name: "pt_kv",
                        list: "/kv",
                        meta: {label: "KV Store", dataProviderName: "turbine"},
                    },
                ]}
                options={{
                    syncWithLocation: true,
                    liveMode: "auto",
                }}
            >
                <Routes>
                    {/* Authenticated routes */}
                    <Route
                        element={
                            <Authenticated
                                key="authenticated-routes"
                                fallback={<UnauthenticatedFallback/>}
                            >
                                <Layout/>
                            </Authenticated>
                        }
                    >
                        <Route
                            index
                            element={
                                <NavigateToResource resource="pt_workflow_status"/>
                            }
                        />
                        <Route path="/workflows/:id/steps" element={<WorkflowSteps/>}/>
                        <Route path="/workflows" element={<WorkflowList/>}/>
                        <Route path="/queues" element={<QueueList/>}/>
                        <Route path="/products" element={<ProductList/>}/>
                        <Route element={<PaddedOutlet/>}>
                            <Route path="/scheduled" element={<ScheduledList/>}/>
                            <Route path="/kv" element={<KVList/>}/>
                            <Route path="/settings" element={<SettingsLayout/>}>
                                <Route index element={<Navigate to="webhooks" replace/>}/>
                                <Route path="webhooks" element={<WebhookList/>}/>
                                <Route path="notifications" element={<NotificationList/>}/>
                            </Route>
                        </Route>
                    </Route>

                    <Route path="/callback" element={<CallbackPage/>}/>
                    <Route path="/forbidden" element={<ForbiddenPage/>}/>

                    {/* Public routes, logged-in users redirected to dashboard */}
                    <Route
                        element={
                            <Authenticated key="auth-pages" fallback={<Outlet/>}>
                                <NavigateToResource resource="pt_workflow_status"/>
                            </Authenticated>
                        }
                    >
                        <Route path="/login" element={<LoginPage/>}/>
                    </Route>
                </Routes>
            </Refine>
        </BrowserRouter>
    );
}

export default App;
