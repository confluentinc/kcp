import type { WizardConfig } from './types'
import { getClusterDataBySourceType } from '@/stores/store'

interface Acl {
  ResourceType: string
  ResourceName: string
  ResourcePatternType: string
  Principal: string
  Host: string
  Operation: string
  PermissionType: string
}

export const createAclMigrationScriptsWizardConfig = (clusterKey: string, sourceType: 'msk' | 'osk' = 'msk'): WizardConfig => {
  const clusterData = getClusterDataBySourceType(sourceType, clusterKey)

  // null = ACLs not recorded (not scanned, or an older kcp); [] = scanned, none.
  const aclsRecorded = clusterData?.kafka_admin_client_information?.acls != null
  const acls: Acl[] = clusterData?.kafka_admin_client_information?.acls || []

  // Build a map of principal -> ACLs
  const principalAclsMap: Record<string, Acl[]> = {}
  for (const acl of acls) {
    if (acl.Principal && acl.Principal !== '') {
      if (!principalAclsMap[acl.Principal]) {
        principalAclsMap[acl.Principal] = []
      }
      principalAclsMap[acl.Principal].push(acl)
    }
  }

  // Get unique principal names for the form
  const principalEnumValues = Object.keys(principalAclsMap)

  return {
    id: 'acl-migration-scripts-wizard',
    title: 'ACL Migration Scripts Wizard',
    description: 'Configure your ACL migration scripts',
    apiEndpoint: '/assets/migration-scripts/acls',
    initial: 'target_cluster_inputs',

    states: {
      target_cluster_inputs: {
        meta: {
          title: 'ACL Migration | Target Cluster Inputs',
          schema: {
            type: 'object',
            properties: {
              target_cluster_id: {
                type: 'string',
                title: 'Confluent Cloud Cluster ID',
              },
              target_cluster_rest_endpoint: {
                type: 'string',
                title: 'Confluent Cloud Cluster REST Endpoint',
              },
            },
            required: ['target_cluster_id', 'target_cluster_rest_endpoint'],
          },
          uiSchema: {
            target_cluster_id: {
              'ui:placeholder': 'e.g., lkc-xxxxxx',
            },
            target_cluster_rest_endpoint: {
              'ui:placeholder': 'e.g., https://xxx.xxx.aws.confluent.cloud:443',
            },
          },
        },
        on: {
          NEXT: [
            {
              target: 'acl_principal_selection',
              actions: 'save_step_data',
            },
          ],
        },
      },
      acl_principal_selection: {
        meta: {
          title: 'ACL Migration | Select Principals',
          description: aclsRecorded
            ? `Select the principals you wish to migrate along with their ACLs to Confluent Cloud from ${clusterData?.name}.`
            : `No ACLs are recorded for ${clusterData?.name}: they were not scanned (skipped, or the scanning principal is not authorized to describe ACLs) or were scanned by an older kcp. Grant DESCRIBE on the CLUSTER resource if needed and rerun kcp scan clusters.`,
          schema: {
            type: 'object',
            properties: {
              source_type: {
                type: 'string',
                title: 'Source Type',
                default: sourceType,
              },
              cluster_id: {
                type: 'string',
                title: 'Cluster ID',
                default: clusterKey,
              },
              selected_principals: {
                type: 'array',
                title: 'Principals',
                default: principalEnumValues,
                description: `Select one or more principals to migrate (${principalEnumValues.length} principals available)`,
                items: {
                  type: 'string',
                  enum: principalEnumValues,
                },
                uniqueItems: true,
                minItems: 1,
              },
            },
            required: ['selected_principals'],
          },
          uiSchema: {
            selected_principals: {
              'ui:widget': 'checkboxes',
              'ui:options': {
                enum: principalEnumValues,
              },
            },
            source_type: {
              'ui:widget': 'hidden',
              'ui:disabled': true,
            },
            cluster_id: {
              'ui:widget': 'hidden',
              'ui:disabled': true,
            },
          },
        },
        on: {
          NEXT: {
            target: 'confirmation',
            actions: 'save_step_data',
          },
          BACK: {
            target: 'target_cluster_inputs',
            actions: 'undo_save_step_data',
          }
        },
      },
      confirmation: {
        meta: {
          title: 'Review Configuration',
          description: 'Review your configuration before generating Terraform files',
        },
        on: {
          CONFIRM: {
            target: 'complete',
          },
          BACK:
          {
            target: 'acl_principal_selection',
            actions: 'undo_save_step_data',
          },
        },
      },
      complete: {
        type: 'final',
        meta: {
          title: 'Configuration Complete',
          message: 'Your principal ACL migration scripts are ready to be processed...',
        },
      },
    },

    guards: {},

    actions: {
      save_step_data: 'save_step_data',
      undo_save_step_data: 'undo_save_step_data',
    },
  }
}
