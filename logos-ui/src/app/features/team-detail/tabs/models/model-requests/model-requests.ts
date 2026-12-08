import { Component, Input, OnInit, computed, inject, signal, ChangeDetectionStrategy } from '@angular/core';
import { DatePipe } from '@angular/common';
import { ModalFormComponent } from '../../../../../shared/components/modal/modal-form/modal-form';
import { ErrorMessageComponent } from '../../../../../shared/components/error-message/error-message';
import {
  ModelRequestService,
  TeamModelLicense,
  TeamModelRequest,
} from '../../../../../core/services/model-request.service';

/**
 * The Model requests section of the team's Models tab: the models this team
 * asked for first, and the license agreements its app admin accepts.
 *
 * Only the team's app admin sees this section — the deployment deliberately
 * bypasses the Logos admin for the team's acceptance. While the deployment
 * requires the Logos admin's acceptance, the team accepts a non-gated model
 * only after the global one exists (the waiting state); while it does not,
 * the team's acceptance is the only one. Gated models are shown as
 * information only: the Logos admin handles access and their licenses.
 */
@Component({
  selector: 'app-team-model-requests',
  standalone: true,
  imports: [DatePipe, ModalFormComponent, ErrorMessageComponent],
  templateUrl: './model-requests.html',
  changeDetection: ChangeDetectionStrategy.OnPush,
  styleUrl: './model-requests.scss',
})
export class TeamModelRequests implements OnInit {
  @Input({ required: true }) teamId!: number;

  private service = inject(ModelRequestService);

  requests = signal<TeamModelRequest[]>([]);
  loading = signal(true);
  error = signal<string | null>(null);
  /**
   * Whether the Logos admin still records the license acceptances (the
   * webservice's REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL setting, true while
   * unset): true while the team's acceptance comes after the global one.
   */
  requireAdminApproval = signal(true);

  // ── License dialog ────────────────────────────────────────────────────────
  licenseTarget = signal<TeamModelRequest | null>(null);
  license = signal<TeamModelLicense | null>(null);
  licenseLoading = signal(false);
  licenseError = signal<string | null>(null);
  acceptChecked = signal(false);
  accepting = signal(false);
  /** Guards against a stale license answer rendering a closed dialog. */
  private licenseGeneration = 0;

  /**
   * The waiting state of the open dialog: the deployment requires the Logos
   * admin's acceptance and it does not exist yet, so the dialog offers the
   * agreement read-only until it does. The approval conditions come from the
   * freshly loaded license, not the list row, so an acceptance that landed
   * between the list loading and the dialog opening is picked up immediately.
   */
  waitingDialog = computed(() => {
    const target = this.licenseTarget();
    if (target === null || target.is_gated === true || !this.requireAdminApproval()) {
      return false;
    }
    const license = this.license();
    const adminApproved = license ? license.admin_approved : target.admin_license_approved;
    const teamApproved = license ? license.approved : target.license_approved;
    return !adminApproved && !teamApproved;
  });

  /**
   * The dialog without the acceptance checkbox: a gated row (the Logos admin
   * handles it) or the waiting state above.
   */
  readOnlyDialog = computed(() => {
    const target = this.licenseTarget();
    return target !== null && (target.is_gated === true || this.waitingDialog());
  });

  ngOnInit(): void {
    void this.loadRequests();
  }

  /** Load the team's requests, or report the failure. */
  private async loadRequests(): Promise<void> {
    this.loading.set(true);
    try {
      const response = await this.service.listTeamRequests(this.teamId);
      this.requests.set(response.models);
      this.requireAdminApproval.set(response.require_admin_license_approval ?? true);
      this.error.set(null);
    } catch {
      this.error.set('Could not load the model requests.');
    } finally {
      this.loading.set(false);
    }
  }

  /** The row's license state as its hover/aria text. */
  licenseFlagTitle(request: TeamModelRequest): string {
    if (request.license_approved) {
      return 'License agreement accepted';
    }
    if (request.is_gated === true) {
      return 'The model is gated — the Logos admin handles access and its license';
    }
    if (this.requireAdminApproval() && !request.admin_license_approved) {
      return "Awaiting the Logos admin's acceptance";
    }
    if (request.license_status === 'available') {
      return 'License agreement not accepted yet';
    }
    if (request.license_status === 'no_license') {
      return 'No license information found on Hugging Face';
    }
    return 'The license has not been fetched yet';
  }

  /** Open the license dialog for a row and load its stored license. */
  openLicenseDialog(request: TeamModelRequest): void {
    this.licenseGeneration++;
    this.licenseTarget.set(request);
    this.license.set(null);
    this.licenseError.set(null);
    this.acceptChecked.set(false);
    void this.loadLicense();
  }

  /** Close the license dialog (close, the backdrop or cancel). */
  closeLicenseDialog(): void {
    this.licenseGeneration++;
    this.licenseTarget.set(null);
    // An in-flight load will not clear the flag for the closed session
    // (its generation no longer matches), so the close does.
    this.licenseLoading.set(false);
    // The stored license is bound to the open session too: drop it, so the
    // exit animation renders an empty dialog instead of a stale one — and
    // the body (guarded by the license, not the target) cannot read a
    // cleared target while it renders.
    this.license.set(null);
  }

  /**
   * Record the team's acceptance of the open model's license. Refused while
   * the checkbox is unchecked — an unchecked box is a "not yet". The
   * acceptance is final: an already-accepted row shows its tick and date and
   * offers no revoke control.
   */
  async acceptLicense(): Promise<void> {
    const target = this.licenseTarget();
    if (!target || !this.acceptChecked() || this.accepting()) return;
    this.accepting.set(true);
    this.licenseError.set(null);
    try {
      await this.service.approveTeamLicense(this.teamId, target.id);
      this.closeLicenseDialog();
      await this.loadRequests();
    } catch (err: unknown) {
      this.licenseError.set(this.messageOf(err) ?? 'Could not record the acceptance.');
    } finally {
      this.accepting.set(false);
    }
  }

  private async loadLicense(): Promise<void> {
    const target = this.licenseTarget();
    const generation = this.licenseGeneration;
    if (!target) return;
    this.licenseLoading.set(true);
    this.licenseError.set(null);
    try {
      const license = await this.service.getTeamLicense(this.teamId, target.id);
      // The dialog may have closed or switched to another model in the
      // meantime: a stale answer must not render then.
      if (generation !== this.licenseGeneration) return;
      this.license.set(license);
    } catch (err: unknown) {
      if (generation !== this.licenseGeneration) return;
      this.licenseError.set(this.messageOf(err) ?? 'Could not load the license.');
    } finally {
      if (generation === this.licenseGeneration) {
        this.licenseLoading.set(false);
      }
    }
  }

  private messageOf(err: unknown): string | null {
    const body = (err as { error?: { error?: string; detail?: string } })?.error;
    return body?.error ?? body?.detail ?? null;
  }
}
