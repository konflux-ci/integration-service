Delete this directory when we remove the code for the old model

This controller is for the appstudio.redhat.com Component. The konflux-ci.dev
Component has a separate, simpler controller. Cleanup and long-term maintenance of
a separate controller is simpler than dealing with cross-apiGroup conversion webhooks.
