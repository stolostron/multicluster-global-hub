# Multicluster Global Hub Manager

The Global Hub Manager is responsible for collecting resource status data into its database via transport, managing managed-hub lifecycle jobs, and driving managed cluster migration.

## Structure

- **manager**
  - **cmd**: Command-line utilities for the manager.
  - **pkg**: Core logic and functionalities.
    - **configs**: Holds configurations, schemas, and related assets.
    - **controllers**: Includes common controllers such as the backup controller.
    - **ha**: High-availability configuration controllers.
    - **migration**: Managed cluster migration controllers and stage handlers.
    - **processes**: Periodically running internal jobs, such as the policy compliance cronjob and managed hub cluster management job.
    - **status**:
      - **conflator**: Merges bundles inserted by transports and prepares them for dispatch.
      - **dispatcher**: Routes bundles or events between components, from transport to conflator, and delivers bundles from the conflator to the database worker pool.
      - **handlers**: Defines how transferred bundles are persisted in the database.
