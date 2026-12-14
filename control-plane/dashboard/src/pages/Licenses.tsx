import { PageHeader } from '../components/UI';
import OpenSourceLicenses from '../components/OpenSourceLicenses';

export function LicensesPage() {
  return (
    <div>
      <PageHeader title="Open-source licences"
        description="The open-source software AgentOven is built with, under the licence each one is published under." />
      <div className="p-4 sm:p-8">
        <OpenSourceLicenses />
      </div>
    </div>
  );
}
